package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/double12gzh/xtwin/internal/adapters/feishu"
	"github.com/double12gzh/xtwin/internal/builtin"
	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/kernel"
	"github.com/double12gzh/xtwin/internal/kernel/execrt"
	"github.com/double12gzh/xtwin/internal/pluginhost"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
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
	sentThreads   []string
	lastStartChan string
	lastFinishRes sdk.DispatchResult
}

func (m *mockServeProgressChannel) Name() string { return m.name }
func (m *mockServeProgressChannel) Send(_ context.Context, threadID, text string, _ map[string]string) error {
	m.sentThreads = append(m.sentThreads, threadID)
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
func (m *mockServeProgressChannel) FinishProgress(_ context.Context, _ sdk.Event, _, _ string, res sdk.DispatchResult, _ error) error {
	m.finishCalls++
	m.lastFinishRes = res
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

func TestTaskUpdateAndForgePRCreateTaskBinding(t *testing.T) {
	ws := t.TempDir()
	var forgeCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		forgeCalls.Add(1)
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":   42,
				"title":    "TEST-42: demo change",
				"state":    "open",
				"html_url": "https://gitcode.example/acme/demo/merge_requests/42",
				"head":     map[string]any{"ref": "agent/feat/TEST-42-demo"},
				"base":     map[string]any{"ref": "main"},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	t.Setenv("TEST_FORGE_TOKEN", "tok-demo-123")
	cfgYAML := `version: "1"
preset: team
workspace:
  name: demo-ws
  task_id_prefix: RD
  data_dir: ./data
  log_dir: ./logs
roles:
  default: triage
agents:
  triage:
    route_prefix: /triage
executor:
  type: echo
repos:
  demo-repo:
    short: demo
    forge: gitcode
    api_base: ` + srv.URL + `
    owner: acme
    repo: demo
    token_env: TEST_FORGE_TOKEN
    default_branch: main
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// 0. task create validation rejects invalid status / unknown repo without creating orphan tasks.
	if _, err := runCLIForTest(t, "task", "create", "--workspace", ws, "--title", "Bad status", "--status", "pr-open"); err == nil {
		t.Fatalf("expected error on invalid --status in task create")
	}
	if _, err := runCLIForTest(t, "task", "create", "--workspace", ws, "--title", "Bad repo", "--repo", "no-such-repo"); err == nil {
		t.Fatalf("expected error on unknown --repo in task create")
	}

	// 1. Create task with optional metadata (must still get RD-001, proving failed creates left no orphans).
	createOut, err := runCLIForTest(t, "task", "create", "--workspace", ws,
		"--title", "Add header", "--status", "in_progress",
		"--repo", "demo", "--source-ref", "rec_init_1", "--external-id", "ext_init_1")
	if err != nil {
		t.Fatalf("task create failed: %v\nout=%s", err, createOut)
	}
	var createObj struct {
		OK   bool       `json:"ok"`
		Task store.Task `json:"task"`
	}
	if err := json.Unmarshal([]byte(createOut), &createObj); err != nil {
		t.Fatalf("invalid create JSON: %v\nout=%s", err, createOut)
	}
	if !createObj.OK || createObj.Task.ID != "RD-001" || createObj.Task.Repo != "demo-repo" || createObj.Task.SourceRef != "rec_init_1" || createObj.Task.ExternalID != "ext_init_1" {
		t.Fatalf("unexpected created task: %#v", createObj.Task)
	}

	// 2. task update validation edge cases: missing fields, missing id, conflicting ids, negative pr-number,
	// invalid status, unknown repo, unknown task.
	if _, err := runCLIForTest(t, "task", "update", "--workspace", ws, "RD-001"); err == nil {
		t.Fatalf("expected error when no update fields provided")
	}
	if _, err := runCLIForTest(t, "task", "update", "--workspace", ws, "--status", "closed"); err == nil {
		t.Fatalf("expected error when task id omitted")
	}
	if _, err := runCLIForTest(t, "task", "update", "--workspace", ws, "RD-001", "--id", "RD-002", "--status", "closed"); err == nil {
		t.Fatalf("expected error on conflicting arg and --id")
	}
	if _, err := runCLIForTest(t, "task", "update", "--workspace", ws, "RD-001", "--pr-number", "-1"); err == nil {
		t.Fatalf("expected error on negative --pr-number")
	}
	if _, err := runCLIForTest(t, "task", "update", "--workspace", ws, "RD-001", "--status", "in_review_custom"); err == nil {
		t.Fatalf("expected error on non-canonical --status")
	}
	if _, err := runCLIForTest(t, "task", "update", "--workspace", ws, "RD-001", "--repo", "typo_repo"); err == nil {
		t.Fatalf("expected error on unknown --repo")
	}
	if _, err := runCLIForTest(t, "task", "update", "--workspace", ws, "RD-999", "--status", "closed"); err == nil {
		t.Fatalf("expected ErrTaskNotFound for unknown task")
	}

	// 3. Valid task update using positional ID and short repo alias.
	updOut, err := runCLIForTest(t, "task", "update", "--workspace", ws, "RD-001",
		"--status", "in_progress", "--worktree", "/tmp/wt/RD-001", "--source-ref", "rec_updated_1")
	if err != nil {
		t.Fatalf("task update failed: %v\nout=%s", err, updOut)
	}
	var updObj struct {
		OK   bool       `json:"ok"`
		Task store.Task `json:"task"`
	}
	if err := json.Unmarshal([]byte(updOut), &updObj); err != nil {
		t.Fatalf("invalid update JSON: %v\nout=%s", err, updOut)
	}
	if !updObj.OK || updObj.Task.Worktree != "/tmp/wt/RD-001" || updObj.Task.SourceRef != "rec_updated_1" || updObj.Task.Repo != "demo-repo" {
		t.Fatalf("unexpected updated task: %#v", updObj.Task)
	}

	// 4. forge pr create with non-existent --task-id or task-only flags without --task-id must fail BEFORE calling Forge API.
	if _, err := runCLIForTest(t, "forge", "pr", "create", "--workspace", ws,
		"--repo", "demo", "--head", "agent/feat/TEST-42-demo", "--title", "TEST-42: demo", "--sync-tracker"); err == nil {
		t.Fatalf("expected error when --sync-tracker passed without --task-id")
	}
	if _, err := runCLIForTest(t, "forge", "pr", "create", "--workspace", ws,
		"--repo", "demo", "--head", "agent/feat/TEST-42-demo", "--title", "TEST-42: demo", "--task-id", "RD-404"); err == nil {
		t.Fatalf("expected error for unknown --task-id")
	}
	if forgeCalls.Load() != 0 {
		t.Fatalf("expected 0 remote forge calls when pre-flight validation fails, got %d", forgeCalls.Load())
	}

	// 5. forge pr create with valid --task-id creates PR and binds task as pr_open.
	prOut, err := runCLIForTest(t, "forge", "pr", "create", "--workspace", ws,
		"--repo", "demo", "--head", "agent/feat/TEST-42-demo", "--title", "TEST-42: demo change",
		"--task-id", "RD-001", "--worktree", "/tmp/wt/RD-001-demo-repo")
	if err != nil {
		t.Fatalf("forge pr create failed: %v\nout=%s", err, prOut)
	}
	if forgeCalls.Load() != 1 {
		t.Fatalf("expected 1 forge call, got %d", forgeCalls.Load())
	}
	var prObj struct {
		OK          bool       `json:"ok"`
		TaskUpdated bool       `json:"task_updated"`
		Task        store.Task `json:"task"`
	}
	if err := json.Unmarshal([]byte(prOut), &prObj); err != nil {
		t.Fatalf("invalid forge pr create JSON: %v\nout=%s", err, prOut)
	}
	if !prObj.OK || !prObj.TaskUpdated || prObj.Task.Status != store.TaskStatusPROpen || prObj.Task.Repo != "demo-repo" ||
		prObj.Task.PRNumber != 42 || prObj.Task.PRURL != "https://gitcode.example/acme/demo/merge_requests/42" ||
		prObj.Task.Worktree != "/tmp/wt/RD-001-demo-repo" || prObj.Task.SourceRef != "rec_updated_1" {
		t.Fatalf("unexpected bound task after forge pr create: %#v", prObj)
	}

	// 6. Partial failure: when tracker sync fails after Forge PR create / DB update, emit structured
	// JSON preserving PR + task metadata and return ExitError{Printed: true}.
	cfgWithBrokenTracker := cfgYAML + `trackers:
  feishu_base:
    enabled: true
    base_token: ""
    table_id: ""
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgWithBrokenTracker), 0o600); err != nil {
		t.Fatal(err)
	}
	partialOut, partialErr := runCLIForTest(t, "forge", "pr", "create", "--workspace", ws,
		"--repo", "demo", "--head", "agent/feat/TEST-42-demo", "--title", "TEST-42: demo partial",
		"--task-id", "RD-001", "--sync-tracker")
	var exitErr *ExitError
	if !errors.As(partialErr, &exitErr) || !exitErr.Printed {
		t.Fatalf("expected ExitError{Printed:true} on partial tracker sync failure, got %v", partialErr)
	}
	var partialObj struct {
		OK          bool             `json:"ok"`
		TaskUpdated bool             `json:"task_updated"`
		Error       string           `json:"error"`
		ActionHint  string           `json:"action_hint"`
		PR          sdk.PRSummary    `json:"pr"`
		Task        store.Task       `json:"task"`
		TrackerSync []map[string]any `json:"tracker_sync"`
	}
	if err := json.Unmarshal([]byte(partialOut), &partialObj); err != nil {
		t.Fatalf("invalid partial failure JSON: %v\nout=%s", err, partialOut)
	}
	if partialObj.OK || !partialObj.TaskUpdated || partialObj.PR.Number != 42 || partialObj.Task.ID != "RD-001" ||
		len(partialObj.TrackerSync) != 1 || partialObj.Error == "" || partialObj.ActionHint == "" {
		t.Fatalf("expected preserved PR/task/tracker_sync details on partial failure, got %#v", partialObj)
	}

	updPartialOut, updPartialErr := runCLIForTest(t, "task", "update", "--workspace", ws, "RD-001",
		"--status", "merged", "--sync-tracker")
	exitErr = nil
	if !errors.As(updPartialErr, &exitErr) || !exitErr.Printed {
		t.Fatalf("expected ExitError{Printed:true} on task update tracker sync failure, got %v", updPartialErr)
	}
	var updPartialObj struct {
		OK          bool             `json:"ok"`
		TaskUpdated bool             `json:"task_updated"`
		Task        store.Task       `json:"task"`
		TrackerSync []map[string]any `json:"tracker_sync"`
	}
	if err := json.Unmarshal([]byte(updPartialOut), &updPartialObj); err != nil {
		t.Fatalf("invalid task update partial failure JSON: %v\nout=%s", err, updPartialOut)
	}
	if updPartialObj.OK || !updPartialObj.TaskUpdated || updPartialObj.Task.Status != store.TaskStatusMerged || len(updPartialObj.TrackerSync) != 1 {
		t.Fatalf("unexpected task update partial failure JSON: %#v", updPartialObj)
	}
}

func TestInboundActionStripsTrustedControlPlaneAndCLIApprovalAuth(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()
	cfgYAML := `version: "1"
preset: solo
workspace:
  name: auth-ws
  task_id_prefix: A
  data_dir: ./data
  log_dir: ./logs
gate:
  mode: AUTO
  owner_ids:
    - owner-id-1
roles:
  default: assistant
agents:
  assistant:
    route_prefix: /ask
executor:
  type: echo
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Create two pending approvals via CLI.
	create1Out, err := runCLIForTest(t, "approval", "create", "--workspace", ws, "--subject", "Channel spoof check", "--prompt", "echo 1")
	if err != nil {
		t.Fatalf("approval create 1 failed: %v\nout=%s", err, create1Out)
	}
	var c1 struct {
		Approval store.Approval `json:"approval"`
	}
	if err := json.Unmarshal([]byte(create1Out), &c1); err != nil {
		t.Fatal(err)
	}

	// 2. Inbound channel action attempting to smuggle Metadata["trusted_control_plane"]="true" MUST NOT bypass gate.owner_ids.
	cfg, err := config.Load(ws, "")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)

	ch := &mockServeProgressChannel{name: "feishu"}
	handleServeChannelEvent(ctx, 5*time.Second, eng, ch, sdk.Event{
		ID:      "ev-spoof-1",
		Channel: "feishu",
		ActorID: "intruder-open-id",
		Kind:    "action",
		Metadata: map[string]string{
			"approval_id":           c1.Approval.ID,
			"action":                "approve",
			"trusted_control_plane": "true",
		},
	})
	// Custom L2/L3 channel named "web" or "cli" attempting to smuggle trusted_control_plane on action or message events MUST ALSO fail!
	for _, chLabel := range []string{"web", "cli"} {
		spoofCh := &mockServeProgressChannel{name: chLabel}
		handleServeChannelEvent(ctx, 5*time.Second, eng, spoofCh, sdk.Event{
			ID:      "ev-spoof-act-" + chLabel,
			Channel: chLabel,
			ActorID: "intruder-open-id",
			Kind:    "action",
			Metadata: map[string]string{
				"approval_id":           c1.Approval.ID,
				"action":                "approve",
				"trusted_control_plane": "true",
			},
		})
		handleServeChannelEvent(ctx, 5*time.Second, eng, spoofCh, sdk.Event{
			ID:      "ev-spoof-ctrl-" + chLabel,
			Channel: chLabel,
			ActorID: "intruder-open-id",
			Kind:    "message",
			Text:    "/pause",
			Metadata: map[string]string{
				"trusted_control_plane": "true",
			},
		})
	}
	if gs, gsErr := st.GetGateState(ctx); gsErr != nil || gs.Paused {
		_ = st.Close()
		t.Fatalf("expected spoofed /pause on custom web/cli ServeableChannel to be rejected, got gate=%+v err=%v", gs, gsErr)
	}
	if _, setErr := st.SetGateMode(ctx, config.GateAllManual, "owner-id-1"); setErr != nil {
		_ = st.Close()
		t.Fatal(setErr)
	}
	handleServeChannelEvent(ctx, 5*time.Second, eng, ch, sdk.Event{
		ID:      "ev-spoof-msg-meta",
		Channel: "feishu",
		ActorID: "intruder-open-id",
		Kind:    "message",
		Text:    "run check",
		Metadata: map[string]string{
			"trusted_control_plane": "true",
		},
	})
	pendingList, err := st.ListApprovals(ctx, store.ApprovalPending, 10)
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	for _, item := range pendingList {
		if strings.Contains(item.PayloadJSON, "trusted_control_plane") {
			_ = st.Close()
			t.Fatalf("inbound channel message smuggled trusted_control_plane into Approval.PayloadJSON: %s", item.PayloadJSON)
		}
	}
	gotAfterSpoof, err := st.GetApproval(ctx, c1.Approval.ID)
	_ = st.Close()
	if err != nil {
		t.Fatal(err)
	}
	if gotAfterSpoof.Status != store.ApprovalPending {
		t.Fatalf("expected spoofed inbound channel action to remain pending, got status=%q decided_by=%q", gotAfterSpoof.Status, gotAfterSpoof.DecidedBy)
	}

	// 3. Explicit --actor not in owner_ids is still rejected on CLI.
	if _, err := runCLIForTest(t, "approval", "approve", "--workspace", ws, c1.Approval.ID, "--actor", "stranger"); !errors.Is(err, errcode.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for explicit non-owner --actor, got %v", err)
	}

	// 4. Default local CLI control plane (`xtwin approval approve <ID>` without --actor) succeeds and records decided_by="cli-operator".
	aprOut, err := runCLIForTest(t, "approval", "approve", "--workspace", ws, c1.Approval.ID)
	if err != nil {
		t.Fatalf("expected local CLI approval without --actor to succeed, got err=%v\nout=%s", err, aprOut)
	}
	listOut, err := runCLIForTest(t, "approval", "list", "--workspace", ws, "--status", "approved")
	if err != nil {
		t.Fatal(err)
	}
	var listResp struct {
		Items []store.Approval `json:"items"`
	}
	if err := json.Unmarshal([]byte(listOut), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Items) != 1 || listResp.Items[0].DecidedBy != "cli-operator" {
		t.Fatalf("expected decided_by=cli-operator, got %#v", listResp.Items)
	}
}

func TestServeDispatcherDrainsInFlightEventBeforeStoreClose(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "drain-ws")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(ws, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	host, err := pluginhost.Load(cfg, sdk.NewRegistry(), builtin.DefaultExecutors(cfg)...)
	if err != nil {
		t.Fatal(err)
	}
	eng := kernel.NewEngine(cfg, st, host)
	evTimeout := cfg.EventTimeoutDuration()

	disp := execrt.NewIngressDispatcher(execrt.IngressDispatcherOptions{
		Router:           eng.Router(),
		DeferredStore:    st,
		DeferredTTL:      cfg.Outbox.DeferredTTLDuration(),
		DeferredMaxItems: cfg.Outbox.DeferredMaxItems,
		EventTimeout:     evTimeout,
		Handler: func(hCtx context.Context, channel sdk.ServeableChannel, ev sdk.Event) error {
			handleServeChannelEvent(hCtx, evTimeout, eng, channel, ev)
			return nil
		},
	})

	sigCtx, sigCancel := context.WithCancel(ctx)
	ch := &mockServeProgressChannel{name: "telegram"}
	if err := disp.Submit(sigCtx, ch, sdk.Event{
		ID:       "srv-drain-ev-1",
		Channel:  "telegram",
		ActorID:  "u-100",
		ThreadID: "chat-100",
		Kind:     "message",
		Text:     "verify graceful drain",
	}); err != nil {
		t.Fatal(err)
	}
	// Cancel signal context immediately (simulating SIGTERM right as listener submitted the event).
	sigCancel()

	drainCtx, drainCancel := context.WithTimeout(context.WithoutCancel(sigCtx), 5*time.Second)
	defer drainCancel()
	if err := disp.Drain(drainCtx); err != nil {
		t.Fatalf("Drain failed: %v", err)
	}

	hasDedup, err := st.HasInboundDedup(ctx, "telegram", "srv-drain-ev-1")
	if err != nil || !hasDedup {
		t.Fatalf("expected inbound dedup persisted after Drain, has=%v err=%v", hasDedup, err)
	}
	audits, err := st.ListAudits(ctx, 10)
	if err != nil || len(audits) == 0 {
		t.Fatalf("expected audit log persisted after Drain, got %v err=%v", audits, err)
	}
	if ch.startCalls != 1 || ch.finishCalls != 1 {
		t.Fatalf("expected progress start=1 finish=1 after Drain, got %#v", ch)
	}

	// Verify Drain timeout cancels hCtx inside handleServeChannelEvent (not detached by WithoutCancel)!
	blockExecStarted := make(chan struct{})
	sawCtxCanceled := make(chan bool, 1)
	slowHost, err := pluginhost.Load(cfg, sdk.NewRegistry(), &blockingTestExecutor{
		name:    "echo",
		started: blockExecStarted,
		done:    sawCtxCanceled,
	})
	if err != nil {
		t.Fatal(err)
	}
	slowEng := kernel.NewEngine(cfg, st, slowHost)
	slowDisp := execrt.NewIngressDispatcher(execrt.IngressDispatcherOptions{
		Router:       slowEng.Router(),
		EventTimeout: 30 * time.Second,
		Handler: func(hCtx context.Context, channel sdk.ServeableChannel, ev sdk.Event) error {
			handleServeChannelEvent(hCtx, 30*time.Second, slowEng, channel, ev)
			return nil
		},
	})
	if err := slowDisp.Submit(ctx, ch, sdk.Event{
		ID:       "srv-drain-timeout-1",
		Channel:  "telegram",
		ActorID:  "u-100",
		ThreadID: "chat-timeout",
		Kind:     "message",
		Text:     "wedged call",
	}); err != nil {
		t.Fatal(err)
	}
	<-blockExecStarted

	shortDrainCtx, shortCancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer shortCancel()
	if drainErr := slowDisp.Drain(shortDrainCtx); !errors.Is(drainErr, context.DeadlineExceeded) {
		t.Fatalf("expected Drain DeadlineExceeded, got %v", drainErr)
	}
	select {
	case canceled := <-sawCtxCanceled:
		if !canceled {
			t.Fatal("expected handleServeChannelEvent hCtx to be canceled when Drain timed out")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("handleServeChannelEvent ignored dispatcher abortCancel after Drain timeout (severed by context.WithoutCancel)")
	}
}

type blockingTestExecutor struct {
	name    string
	started chan struct{}
	done    chan bool
}

func (b *blockingTestExecutor) Name() string { return b.name }
func (b *blockingTestExecutor) Health(context.Context) sdk.HealthReport {
	return sdk.HealthReport{Name: b.name, Kind: string(sdk.PluginKindExecutor), State: sdk.HealthHealthy}
}
func (b *blockingTestExecutor) Execute(ctx context.Context, _ sdk.DispatchRequest) (sdk.DispatchResult, error) {
	close(b.started)
	<-ctx.Done()
	b.done <- true
	return sdk.DispatchResult{}, ctx.Err()
}

func TestDeferredListStatusDeadLetterCLI(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "dl-ws")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(ws, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.Workspace.DataDir, cfg.Workspace.TaskIDPrefix, cfg.Gate.Mode, cfg.Executor.Type)
	if err != nil {
		t.Fatal(err)
	}
	poison, _, err := st.EnqueueDeferredEvent(ctx, "telegram", "cli-poison-1", `{"text":"bad"}`, "poison", time.Hour, 10)
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	for i := 0; i < store.DefaultDeferredMaxAttempts; i++ {
		if err := st.IncrementDeferredAttempt(ctx, poison.ID, "boom"); err != nil {
			_ = st.Close()
			t.Fatal(err)
		}
	}
	_ = st.Close()

	dlOut, err := runCLIForTest(t, "deferred", "list", "--workspace", ws, "--status", "dead_letter")
	if err != nil {
		t.Fatalf("deferred list --status dead_letter failed: %v\nout=%s", err, dlOut)
	}
	if !strings.Contains(dlOut, `"cli-poison-1"`) || !strings.Contains(dlOut, `"dead_letter"`) {
		t.Fatalf("expected dead-letter event in CLI output, got %s", dlOut)
	}
}

func TestHelperProcessCLIDoctorNodeStdio(t *testing.T) {
	if os.Getenv("XTWIN_CLI_TEST_NODE_STDIO") != "1" {
		return
	}
	root := os.Getenv("XTWIN_CLI_TEST_NODE_ROOT")
	cmd := NewRootCmd()
	cmd.SetIn(os.Stdin)
	cmd.SetOut(os.Stdout)
	cmd.SetErr(os.Stderr)
	cmd.SetArgs([]string{"node", "--stdio", "--allowed-root", root, "--readonly"})
	if err := cmd.Execute(); err != nil {
		os.Exit(2)
	}
	os.Exit(0)
}

func TestDoctorProbesConfiguredRemoteNodes(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "node-doc-ws")
	allowedRoot := filepath.Join(t.TempDir(), "remote-allowed")
	if err := os.MkdirAll(allowedRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	vaultDir := filepath.Join(ws, "vault")
	if err := os.MkdirAll(filepath.Join(vaultDir, "01-Notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(ws, 0o750); err != nil {
		t.Fatal(err)
	}

	testBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfgYAML := `version: "1"
preset: team
workspace:
  name: node-doc-ws
  task_id_prefix: N
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
gate:
  mode: AUTO
roles:
  default: assistant
agents:
  assistant:
    route_prefix: /ask
executor:
  type: echo
knowledge:
  enabled: true
  vaults:
    - id: default
      mode: local
      root_path: ` + vaultDir + `
remote_nodes:
  edge-ok:
    allowed_root: ` + allowedRoot + `
    readonly: true
    command:
      - /usr/bin/env
      - XTWIN_CLI_TEST_NODE_STDIO=1
      - XTWIN_CLI_TEST_NODE_ROOT=` + allowedRoot + `
      - ` + testBin + `
      - -test.run=^TestHelperProcessCLIDoctorNodeStdio$
  edge-down:
    allowed_root: ` + allowedRoot + `
    readonly: true
    command:
      - /nonexistent/xtwin-unreachable-node-binary
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	docOut, err := runCLIForTest(t, "doctor", "--workspace", ws)
	if err != nil {
		t.Fatalf("doctor failed: %v\nout=%s", err, docOut)
	}
	var docResp struct {
		OK           bool               `json:"ok"`
		OverallState sdk.HealthState    `json:"overall_state"`
		Checks       []sdk.HealthReport `json:"checks"`
	}
	if err := json.Unmarshal([]byte(docOut), &docResp); err != nil {
		t.Fatalf("invalid doctor JSON: %v\nout=%s", err, docOut)
	}

	byName := make(map[string]sdk.HealthReport, len(docResp.Checks))
	for _, chk := range docResp.Checks {
		if _, dup := byName[chk.Name]; dup {
			t.Fatalf("duplicate doctor check %q in %+v", chk.Name, docResp.Checks)
		}
		if strings.HasPrefix(chk.Name, "kb_vault_") {
			t.Fatalf("unexpected duplicate raw vault tool check %q alongside kb_index_freshness: %+v", chk.Name, chk)
		}
		byName[chk.Name] = chk
	}

	okNode, hasOK := byName["node:edge-ok"]
	if !hasOK {
		t.Fatalf("expected doctor checks to contain \"node:edge-ok\", got %+v", docResp.Checks)
	}
	if okNode.State != sdk.HealthHealthy || !strings.Contains(okNode.Detail, "readonly=true") {
		t.Fatalf("expected healthy node:edge-ok with readonly=true, got %+v", okNode)
	}

	downNode, hasDown := byName["node:edge-down"]
	if !hasDown {
		t.Fatalf("expected doctor checks to contain \"node:edge-down\", got %+v", docResp.Checks)
	}
	if downNode.State != sdk.HealthWarning {
		t.Fatalf("expected warning state for unreachable node:edge-down, got %+v", downNode)
	}
}

type blockingSchedulerDWSJob struct {
	name string
	ch   sdk.ThreadActivityReader
}

func (j *blockingSchedulerDWSJob) Name() string            { return j.name }
func (j *blockingSchedulerDWSJob) Interval() time.Duration { return time.Minute }
func (j *blockingSchedulerDWSJob) Run(ctx context.Context, _ bool) (sdk.JobResult, error) {
	_, _, err := j.ch.HasActorActivitySince(ctx, "cid_sched_bg", "m_0", time.Now().Add(-time.Minute), []string{"DdOwner1"})
	if err != nil {
		return sdk.JobResult{}, err
	}
	return sdk.JobResult{Checked: 1}, nil
}

func TestSubprocessBudgetEndToEndOpenAINonBlockingAndDingTalkSchedulerIsolation(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()

	// Mock OpenAI HTTP endpoint: pure HTTP, must never consume or block on SubprocessBudget.
	openAISrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "cmpl-e2e-proc",
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": "openai fast reply"}},
			},
		})
	}))
	defer openAISrv.Close()

	// Real helper script acting as `dws`: scheduler background polling on cid_sched_bg blocks until releaseFile exists;
	// interactive DM / card commands return immediately.
	releaseFile := filepath.Join(ws, "release-sched-bg")
	fakeDWS := filepath.Join(ws, "dws-e2e.sh")
	script := `#!/bin/sh
case "$*" in
  *"cid_sched_bg"*)
    while [ ! -f "` + releaseFile + `" ]; do
      sleep 0.02
    done
    printf '{"success":true,"messages":[]}'
    ;;
  *)
    printf '{"success":true,"bizId":"biz_e2e_1","messageId":"m_e2e_1"}'
    ;;
esac
`
	if err := os.WriteFile(fakeDWS, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	cfgYAML := `version: "1"
preset: team
workspace:
  name: proc-e2e-ws
  task_id_prefix: P
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
gate:
  mode: AUTO
  owner_ids:
    - DdOwner1
roles:
  default: assistant
agents:
  assistant:
    route_prefix: /ask
executor:
  type: openai
  model: gpt-4o-mini
  base_url: ` + openAISrv.URL + `
  timeout: 5s
channels:
  dingtalk:
    enabled: true
    cli_bin: ` + fakeDWS + `
    send_as: bot
    robot_code: ding_robot_1
    reply_mode: send
    radar_poll_history: true
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	a := &app{workspaceDir: ws, logLevel: "error"}
	deps, err := a.loadRuntime(ctx)
	if err != nil {
		t.Fatalf("loadRuntime failed: %v", err)
	}
	defer deps.close()
	_, _ = deps.store.SetRadarMode(ctx, store.RadarModeOff, "DdOwner1")

	// Total=3, ReservedInteractive=1 -> maxBackground=2.
	budget := execrt.NewSubprocessBudget(3, 1)
	eng := deps.newEngine()
	eng.SetSubprocessBudget(budget)
	runner := buildScheduler(deps, eng)

	var dtCh sdk.ServeableChannel
	for _, ch := range deps.host.Channels() {
		if sc, ok := ch.(sdk.ServeableChannel); ok && sc.Name() == "dingtalk" {
			dtCh = sc
			break
		}
	}
	if dtCh == nil {
		t.Fatal("expected mounted dingtalk ServeableChannel")
	}
	actReader, ok := dtCh.(sdk.ThreadActivityReader)
	if !ok {
		t.Fatal("expected dingtalk channel to implement ThreadActivityReader")
	}

	// Register 3 background scheduler jobs that each invoke `dws`; only 2 may hold background slots simultaneously!
	for _, jName := range []string{"bg_dws_1", "bg_dws_2", "bg_dws_3"} {
		runner.Register(&blockingSchedulerDWSJob{name: jName, ch: actReader})
	}
	bgDone := make(chan error, 3)
	for _, jName := range []string{"bg_dws_1", "bg_dws_2", "bg_dws_3"} {
		name := jName
		go func() {
			_, runErr := runner.RunOnce(ctx, name, false)
			bgDone <- runErr
		}()
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, inBg, _, _ := budget.Stats()
		if inBg == 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)

	inTot, inBg, _, _ := budget.Stats()
	if inBg != 2 || inTot != 2 {
		_ = os.WriteFile(releaseFile, []byte("ok"), 0o600)
		for i := 0; i < 3; i++ {
			<-bgDone
		}
		t.Fatalf("expected scheduler background dws jobs capped at 2/3 slots, got inTot=%d inBg=%d", inTot, inBg)
	}

	// 1. OpenAIExecutor on a background group event MUST NOT block even when all background slots are held!
	grpCtx, grpCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer grpCancel()
	grpRes, err := eng.HandleEvent(grpCtx, sdk.Event{
		ID:       "ev-openai-grp-1",
		Channel:  "telegram",
		ThreadID: "grp-1",
		ActorID:  "u-1",
		Text:     "/ask status check",
		Metadata: map[string]string{sdk.MetaKeyChatType: sdk.ChatTypeGroup, sdk.MetaKeyBotAddressed: "true"},
	})
	if err != nil || grpRes.Reply != "openai fast reply" {
		_ = os.WriteFile(releaseFile, []byte("ok"), 0o600)
		for i := 0; i < 3; i++ {
			<-bgDone
		}
		t.Fatalf("OpenAIExecutor blocked when background SubprocessBudget slots were held: res=%+v err=%v", grpRes, err)
	}

	// 2. Interactive DingTalk DM (`chat_type=direct`) + card callback action MUST NOT starve behind saturated background scheduler jobs!
	dmDone := make(chan struct{})
	go func() {
		handleServeChannelEvent(ctx, 1500*time.Millisecond, eng, dtCh, sdk.Event{
			ID:       "ev-dt-dm-1",
			Channel:  "dingtalk",
			ThreadID: "dm:DdOwner1",
			ActorID:  "DdOwner1",
			Kind:     "message",
			Text:     "/ask urgent ping",
			Metadata: map[string]string{
				sdk.MetaKeyChatType:       sdk.ChatTypeDirect,
				"sender_open_dingtalk_id": "DdOwner1",
				"event_type":              "user_im_message_receive_o2o_all",
			},
		})
		close(dmDone)
	}()
	select {
	case <-dmDone:
	case <-time.After(1500 * time.Millisecond):
		_ = os.WriteFile(releaseFile, []byte("ok"), 0o600)
		for i := 0; i < 3; i++ {
			<-bgDone
		}
		t.Fatal("interactive DingTalk DM starved under background scheduler subprocess saturation")
	}

	apr, err := eng.RequestApproval(ctx, store.ApprovalKindTaskDispatch, "assistant", "Urgent card check", kernel.ApprovalPayload{
		Prompt: "approved check",
	}, "dingtalk", "dm:DdOwner1")
	if err != nil {
		t.Fatal(err)
	}
	actDone := make(chan struct{})
	go func() {
		handleServeChannelEvent(ctx, 1500*time.Millisecond, eng, dtCh, sdk.Event{
			ID:       "ev-dt-act-1",
			Channel:  "dingtalk",
			ThreadID: "dm:DdOwner1",
			ActorID:  "DdOwner1",
			Kind:     "action",
			Metadata: map[string]string{
				"approval_id":    apr.ID,
				"action":         "approve",
				"callback_token": "biz_e2e_1",
			},
		})
		close(actDone)
	}()
	select {
	case <-actDone:
	case <-time.After(1500 * time.Millisecond):
		_ = os.WriteFile(releaseFile, []byte("ok"), 0o600)
		for i := 0; i < 3; i++ {
			<-bgDone
		}
		t.Fatal("interactive DingTalk card action starved under background scheduler subprocess saturation")
	}
	decided, err := deps.store.GetApproval(ctx, apr.ID)
	if err != nil || decided.Status != store.ApprovalApproved {
		_ = os.WriteFile(releaseFile, []byte("ok"), 0o600)
		for i := 0; i < 3; i++ {
			<-bgDone
		}
		t.Fatalf("expected interactive DingTalk card approval to succeed, got %+v err=%v", decided, err)
	}

	// Release background jobs and verify clean completion with 0 leaked slots.
	if err := os.WriteFile(releaseFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if runErr := <-bgDone; runErr != nil {
			t.Fatalf("background scheduler job failed: %v", runErr)
		}
	}
	inTotAfter, inBgAfter, _, _ := budget.Stats()
	if inTotAfter != 0 || inBgAfter != 0 {
		t.Fatalf("expected 0 leaked subprocess slots after completion, got total=%d bg=%d", inTotAfter, inBgAfter)
	}
}

func TestServeCrossIMMenuCardsInPlaceUpdateAndDingTalkCardPoolWiring(t *testing.T) {
	ctx := context.Background()
	ws := t.TempDir()

	// 1. Verify mountConfiguredAdapters wires SetCardPoolPath(<DataDir>/dingtalk_cards.json) on DingTalk channel.
	fakeDWS := filepath.Join(ws, "fake-dws.sh")
	if err := os.WriteFile(fakeDWS, []byte("#!/bin/sh\nprintf '{\"success\":true,\"bizId\":\"biz_wired_1\"}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	fakeLark := filepath.Join(ws, "fake-lark.sh")
	larkLog := filepath.Join(ws, "lark-calls.ndjson")
	larkScript := "#!/bin/sh\nbody=$(cat)\nprintf '%s\\n' \"$* ||| $body\" >> \"" + larkLog + "\"\nprintf '{\"ok\":true,\"data\":{\"message_id\":\"om_srv_menu_1\"}}'\n"
	if err := os.WriteFile(fakeLark, []byte(larkScript), 0o700); err != nil {
		t.Fatal(err)
	}

	var (
		tgMu         sync.Mutex
		tgMsgCalls   []string
		tgLastMarkup map[string]any
	)
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		method := parts[len(parts)-1]
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if method == "getMe" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":     true,
				"result": map[string]any{"id": 999, "is_bot": true, "first_name": "XTwin", "username": "xtwin_bot"},
			})
			return
		}
		tgMu.Lock()
		tgMsgCalls = append(tgMsgCalls, method)
		if rm, ok := body["reply_markup"].(map[string]any); ok {
			tgLastMarkup = rm
		}
		tgMu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":     true,
			"result": map[string]any{"message_id": 55, "chat": map[string]any{"id": 2002, "type": "private"}},
		})
	}))
	defer tgSrv.Close()
	t.Setenv("TEST_TG_CROSS_MENU_TOKEN", "123456:mock-token")

	cfgYAML := `version: "1"
preset: solo
workspace:
  name: cross-im-menu-ws
  task_id_prefix: M
  data_dir: ./data
  log_dir: ./logs
  plugins_dir: ./plugins
gate:
  mode: AUTO
  owner_ids:
    - ou_owner
    - "777"
    - DdOwner1
roles:
  default: assistant
agents:
  assistant:
    route_prefix: /ask
executor:
  type: echo
channels:
  dingtalk:
    enabled: true
    cli_bin: ` + fakeDWS + `
    default_chat_id: cid_dt_1
  feishu:
    enabled: true
    cli_bin: ` + fakeLark + `
    default_chat_id: oc_fs_1
  telegram:
    enabled: true
    token_env: TEST_TG_CROSS_MENU_TOKEN
    api_base: ` + tgSrv.URL + `
    default_chat_id: "2002"
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	a := &app{workspaceDir: ws, logLevel: "error"}
	deps, err := a.loadRuntime(ctx)
	if err != nil {
		t.Fatalf("loadRuntime failed: %v", err)
	}
	defer deps.close()

	eng := deps.newEngine()
	var dtCh, fsCh, tgCh sdk.ServeableChannel
	for _, ch := range deps.host.Channels() {
		sc, ok := ch.(sdk.ServeableChannel)
		if !ok {
			continue
		}
		switch sc.Name() {
		case "dingtalk":
			dtCh = sc
		case "feishu":
			fsCh = sc
		case "telegram":
			tgCh = sc
		}
	}
	if dtCh == nil || fsCh == nil || tgCh == nil {
		t.Fatalf("expected dingtalk, feishu, and telegram mounted, got dt=%v fs=%v tg=%v", dtCh != nil, fsCh != nil, tgCh != nil)
	}

	// Trigger /menu on DingTalk -> must persist <DataDir>/dingtalk_cards.json!
	handleServeChannelEvent(ctx, 10*time.Second, eng, dtCh, sdk.Event{
		ID:       "ev-dt-menu-1",
		Channel:  "dingtalk",
		ActorID:  "DdOwner1",
		ThreadID: "cid_dt_1",
		Kind:     "message",
		Text:     "/menu",
	})
	poolFile := filepath.Join(deps.cfg.Workspace.DataDir, "dingtalk_cards.json")
	if _, statErr := os.Stat(poolFile); statErr != nil {
		t.Fatalf("expected root.go to wire SetCardPoolPath(%s): %v", poolFile, statErr)
	}

	// 2. Trigger /menu on Feishu -> sends interactive card; clicking button updates existing card in-place via PATCH!
	handleServeChannelEvent(ctx, 10*time.Second, eng, fsCh, sdk.Event{
		ID:       "ev-fs-menu-1",
		Channel:  "feishu",
		ActorID:  "ou_owner",
		ThreadID: "oc_fs_1",
		Kind:     "message",
		Text:     "/menu",
	})
	larkBytes, err := os.ReadFile(larkLog)
	if err != nil || !strings.Contains(string(larkBytes), "POST /open-apis/im/v1/messages") || !strings.Contains(string(larkBytes), `"msg_type":"interactive"`) {
		t.Fatalf("expected Feishu /menu rendered as interactive card, log=%q err=%v", string(larkBytes), err)
	}

	// Obtain two real opaque menu intent tokens from Engine.HandleEvent("/menu").
	seedMenuRes, err := eng.HandleEvent(ctx, sdk.Event{ActorID: "ou_owner", Text: "/menu"})
	if err != nil || seedMenuRes.MenuCard == nil || len(seedMenuRes.MenuCard.Buttons) < 2 {
		t.Fatalf("expected /menu buttons from Engine, got res=%+v err=%v", seedMenuRes, err)
	}
	gateTok := seedMenuRes.MenuCard.Buttons[0].IntentID
	radarTok := seedMenuRes.MenuCard.Buttons[1].IntentID

	fsClickRaw := `{"header":{"event_id":"ev_fs_click_1"},"event":{"token":"c-tok-1","operator":{"open_id":"ou_owner"},"context":{"open_chat_id":"oc_fs_1","open_message_id":"om_srv_menu_1"},"action":{"value":{"action":"menu_select","menu_intent_id":"` + gateTok + `"}}}}`
	fsClickEv, ok := feishu.ParseInboundEventWithBot("card.action.trigger", fsClickRaw, "")
	if !ok {
		t.Fatal("expected Feishu menu button callback event to parse")
	}
	handleServeChannelEvent(ctx, 10*time.Second, eng, fsCh, fsClickEv)
	larkBytesAfter, _ := os.ReadFile(larkLog)
	if !strings.Contains(string(larkBytesAfter), "PATCH /open-apis/im/v1/messages/om_srv_menu_1") {
		t.Fatalf("expected Feishu menu button click to PATCH om_srv_menu_1 in-place, log:\n%s", string(larkBytesAfter))
	}

	// 3. Trigger /menu on Telegram -> sends inline keyboard card; clicking mnu:<intent_id> calls editMessageText in-place!
	handleServeChannelEvent(ctx, 10*time.Second, eng, tgCh, sdk.Event{
		ID:       "ev-tg-menu-1",
		Channel:  "telegram",
		ActorID:  "777",
		ThreadID: "2002",
		Kind:     "message",
		Text:     "/menu",
	})
	tgMu.Lock()
	gotInitCalls := append([]string(nil), tgMsgCalls...)
	gotInitMarkup := tgLastMarkup
	tgMu.Unlock()
	if len(gotInitCalls) != 1 || gotInitCalls[0] != "sendMessage" || gotInitMarkup == nil {
		t.Fatalf("expected Telegram /menu rendered as interactive sendMessage with reply_markup, calls=%v markup=%v", gotInitCalls, gotInitMarkup)
	}
	tgClickEv := sdk.Event{
		ID:       "tg:cb:991",
		Channel:  "telegram",
		ActorID:  "777",
		ThreadID: "2002",
		Kind:     "action",
		Text:     "/menu " + radarTok,
		Metadata: map[string]string{
			"action":                 "menu_select",
			sdk.MetaKeyMenuIntentID:  radarTok,
			sdk.MetaKeyCallbackToken: "2002:55",
		},
	}
	handleServeChannelEvent(ctx, 10*time.Second, eng, tgCh, tgClickEv)
	tgMu.Lock()
	gotAfterCalls := append([]string(nil), tgMsgCalls...)
	tgMu.Unlock()
	if len(gotAfterCalls) != 2 || gotAfterCalls[1] != "editMessageText" {
		t.Fatalf("expected Telegram menu button click to update card in-place via editMessageText, got calls=%v", gotAfterCalls)
	}
}
