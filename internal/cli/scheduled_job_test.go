package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
)

func TestCLIJobScheduleListCancelAndForgeDistinctReviewerGate(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "sched-ws")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v", err)
	}

	// 1. Schedule, list scheduled, and cancel one-shot action via CLI!
	schOut, err := runCLIForTest(t, "job", "schedule", "--workspace", ws, "--at", "+15m", "--agent", "assistant", "--prompt", "Verify order-api health", "--post-check-after", "5m")
	if err != nil {
		t.Fatalf("job schedule failed: %v\nout=%s", err, schOut)
	}
	var schPayload struct {
		OK     bool                  `json:"ok"`
		Action store.ScheduledAction `json:"action"`
	}
	if err := json.Unmarshal([]byte(schOut), &schPayload); err != nil || !schPayload.OK || !strings.HasPrefix(schPayload.Action.ID, "SCH-") || schPayload.Action.PostCheckDelaySec != 300 {
		t.Fatalf("unexpected job schedule output: %+v out=%s err=%v", schPayload, schOut, err)
	}

	listOut, err := runCLIForTest(t, "job", "scheduled", "--workspace", ws)
	if err != nil || !strings.Contains(listOut, schPayload.Action.ID) {
		t.Fatalf("expected scheduled action %s in job scheduled list, got err=%v out=%s", schPayload.Action.ID, err, listOut)
	}

	cancelOut, err := runCLIForTest(t, "job", "cancel", "--workspace", ws, schPayload.Action.ID)
	if err != nil || !strings.Contains(cancelOut, `"cancelled"`) {
		t.Fatalf("job cancel failed: err=%v out=%s", err, cancelOut)
	}

	// 2. Forge PR creation enforces require_distinct_reviewer: true (including --draft) until distinct reviewer approves matching SHA!
	mockForge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_, _ = w.Write([]byte(`{"number":77,"title":"Add breaker","state":"open","html_url":"https://forge.example/pr/77","head":{"ref":"feat/T-001"}}`))
	}))
	defer mockForge.Close()
	t.Setenv("TEST_FORGE_TOKEN", "tok-test")

	cfgYAML := `version: "1"
preset: team
workspace:
  name: sched-ws
  task_id_prefix: T
  data_dir: data
  log_dir: logs
  plugins_dir: plugins
identity:
  display_name: XTwin
  reply_prefix: "[XTwin]"
gate:
  mode: AUTO
  max_handoff_hops: 8
roles:
  default: coder
agents:
  coder:
    route_prefix: /code
  reviewer:
    route_prefix: /review
repos:
  order-api:
    short: order
    forge: github
    api_base: "` + mockForge.URL + `"
    owner: acme
    repo: order-api
    token_env: TEST_FORGE_TOKEN
    default_branch: main
    require_distinct_reviewer: true
executor:
  type: echo
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	taskOut, err := runCLIForTest(t, "task", "create", "--workspace", ws, "--title", "Add breaker", "--agent", "coder")
	if err != nil {
		t.Fatal(err)
	}
	var taskRes struct {
		Task store.Task `json:"task"`
	}
	if err := json.Unmarshal([]byte(taskOut), &taskRes); err != nil {
		t.Fatal(err)
	}

	// Unreviewed task rejected by forge pr create (both normal and --draft) when require_distinct_reviewer: true!
	_, prBlockErr := runCLIForTest(t, "forge", "pr", "create", "--workspace", ws, "--repo", "order-api", "--head", "feat/T-001", "--title", "Add breaker", "--task-id", taskRes.Task.ID, "--head-sha", "sha-ok-1")
	if !errors.Is(prBlockErr, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked when require_distinct_reviewer=true and task unreviewed, got %v", prBlockErr)
	}
	_, draftBlockErr := runCLIForTest(t, "forge", "pr", "create", "--workspace", ws, "--repo", "order-api", "--head", "feat/T-001", "--title", "Add breaker", "--draft", "--task-id", taskRes.Task.ID, "--head-sha", "sha-ok-1")
	if !errors.Is(draftBlockErr, errcode.ErrGateBlocked) {
		t.Fatalf("expected ErrGateBlocked even with --draft when require_distinct_reviewer=true and task unreviewed, got %v", draftBlockErr)
	}

	// Record distinct reviewer handoff on sha-ok-1, then forge pr create succeeds!
	st, err := store.Open(context.Background(), filepath.Join(ws, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.HandoffTask(context.Background(), store.TaskHandoffRequest{
		TaskID:     taskRes.Task.ID,
		ActorAgent: "coder",
		ToAgent:    "reviewer",
		Role:       "implement",
		CommitSHA:  "sha-ok-1",
		MaxHops:    8,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.HandoffTask(context.Background(), store.TaskHandoffRequest{
		TaskID:     taskRes.Task.ID,
		ActorAgent: "reviewer",
		ToAgent:    "coder",
		Role:       "review",
		CommitSHA:  "sha-ok-1",
		MaxHops:    8,
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	prOKOut, err := runCLIForTest(t, "forge", "pr", "create", "--workspace", ws, "--repo", "order-api", "--head", "feat/T-001", "--title", "Add breaker", "--task-id", taskRes.Task.ID, "--head-sha", "sha-ok-1")
	if err != nil || !strings.Contains(prOKOut, `"number": 77`) {
		t.Fatalf("expected forge pr create to succeed after distinct review, got err=%v out=%s", err, prOKOut)
	}

	// L1 declarative pack agent must also be accepted by `xtwin job schedule --agent <pack-agent>`!
	packDir := filepath.Join(ws, "plugins", "triage-pack")
	if err := os.MkdirAll(packDir, 0o750); err != nil {
		t.Fatal(err)
	}
	packManifest := "api_version: xtwin.io/v1alpha1\nname: triage-pack\nversion: 0.1.0\nkind: pack\ntransport: declarative\nagent_name: triage-bot\nroute_prefix: /triage\n"
	if err := os.WriteFile(filepath.Join(packDir, "plugin.yaml"), []byte(packManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	schedPackOut, err := runCLIForTest(t, "job", "schedule", "--workspace", ws, "--at", "+15m", "--expires-at", "+1h", "--agent", "triage-bot", "--prompt", "Run triage sweep")
	if err != nil || !strings.Contains(schedPackOut, `"target_agent": "triage-bot"`) || !strings.Contains(schedPackOut, `"expires_at":`) {
		t.Fatalf("expected job schedule to accept L1 declarative agent triage-bot and --expires-at, got err=%v out=%s", err, schedPackOut)
	}
}
