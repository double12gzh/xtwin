package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/logger"
)

func TestCLIWhyAndRouteEvalSuite(t *testing.T) {
	ctx := context.Background()
	ws := filepath.Join(t.TempDir(), "why-eval-ws")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v", err)
	}

	clsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"intent\":\"ignore\",\"confidence\":0.92,\"reason\":\"lunch chat\"}"}}]}`))
	}))
	defer clsSrv.Close()
	t.Setenv("TEST_CLS_KEY", "sk-test-classifier")

	cfgYAML := `version: "1"
preset: solo
workspace:
  name: why-eval-ws
  task_id_prefix: T
  data_dir: data
  log_dir: logs
  plugins_dir: plugins
identity:
  display_name: XTwin
  reply_prefix: "[XTwin]"
gate:
  mode: AUTO
  owner_ids:
    - ops-owner
roles:
  default: assistant
agents:
  assistant:
    route_prefix: /ask
    soul_file: agents/assistant/SOUL.md
  ops-bot:
    route_prefix: /ops
    mention_aliases:
      - ops-bot
    match_keywords:
      - "(?i)order-api|p95"
admission:
  enabled: true
  filter_pure_ack: true
  classifier:
    enabled: true
    base_url: ` + clsSrv.URL + `
    api_key_env: TEST_CLS_KEY
    model: gpt-4o-mini
executor:
  type: echo
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Evaluate route fixture BEFORE opening any SQLite DB — verify zero side effects (no xtwin.db created!).
	casesPath := filepath.Join(ws, "cases.json")
	casesJSON := `[
  {
    "id": "c1-ops-prefix",
    "channel": "feishu",
    "chat_type": "group",
    "actor_id": "u1",
    "text": "/ops check order-api pods",
    "expected_allowed": true,
    "expected_agent": "ops-bot",
    "expected_mode": "direct"
  },
  {
    "id": "c2-pure-ack",
    "channel": "feishu",
    "chat_type": "group",
    "actor_id": "u2",
    "text": "收到谢谢",
    "expected_allowed": false,
    "expected_agent": "",
    "expected_mode": ""
  },
  {
    "id": "c3-keyword",
    "channel": "feishu",
    "chat_type": "group",
    "actor_id": "u3",
    "text": "order-api p95 spiked to 1200ms",
    "quoted_text": "previous deploy notice",
    "expected_allowed": true,
    "expected_agent": "ops-bot",
    "expected_mode": "direct"
  }
]`
	if err := os.WriteFile(casesPath, []byte(casesJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	evalOut, err := runCLIForTest(t, "route", "eval", "--workspace", ws, "--cases", casesPath)
	if err != nil {
		t.Fatalf("route eval failed: %v\nout=%s", err, evalOut)
	}
	if _, statErr := os.Stat(filepath.Join(ws, "data", "xtwin.db")); statErr == nil {
		t.Fatal("expected xtwin route eval to have zero DB side effects, but data/xtwin.db was created")
	}
	var evalRes struct {
		OK           bool    `json:"ok"`
		Total        int     `json:"total"`
		Passed       int     `json:"passed"`
		PassRate     float64 `json:"pass_rate"`
		LatencyP50US int64   `json:"latency_p50_us"`
		LatencyP95US int64   `json:"latency_p95_us"`
		PerAgent     map[string]struct {
			Precision float64 `json:"precision"`
			Recall    float64 `json:"recall"`
			F1        float64 `json:"f1"`
		} `json:"per_agent"`
	}
	if err := json.Unmarshal([]byte(evalOut), &evalRes); err != nil || !evalRes.OK || evalRes.Total != 3 || evalRes.Passed != 3 || evalRes.PassRate != 1.0 {
		t.Fatalf("unexpected route eval output:\n%s\nerr=%v", evalOut, err)
	}
	if evalRes.PerAgent["ops-bot"].F1 != 1.0 {
		t.Fatalf("expected F1=1.0 for ops-bot, got %+v", evalRes.PerAgent["ops-bot"])
	}

	// Verify --live-classifier exercises Stage-2 IntentClassifier on ambiguous group chatter.
	liveCasesPath := filepath.Join(ws, "live-cases.json")
	liveCasesJSON := `[{"id":"live-1","channel":"feishu","chat_type":"group","actor_id":"u4","text":"anyone ordering lunch today","expected_allowed":false}]`
	if err := os.WriteFile(liveCasesPath, []byte(liveCasesJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	liveOut, err := runCLIForTest(t, "route", "eval", "--workspace", ws, "--cases", liveCasesPath, "--live-classifier")
	if err != nil || !strings.Contains(liveOut, `"pass_rate": 1`) {
		t.Fatalf("expected --live-classifier to drop lunch chatter with pass_rate=1, got err=%v\n%s", err, liveOut)
	}

	// 2. Seed correlated causal chain and verify `xtwin why` across request_id, task_id, approval_id, and effect_id!
	a := &app{workspaceDir: ws}
	deps, err := a.loadRuntime(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reqCtx := logger.WithRequestID(ctx, "req-cli-why-1")
	task, err := deps.store.CreateTask(reqCtx, "Roll back payment-worker", "ops-bot", store.TaskStatusInProgress, "feishu", "", "req-cli-why-1")
	if err != nil {
		deps.close()
		t.Fatal(err)
	}
	apr, err := deps.store.CreateApproval(reqCtx, store.Approval{
		Kind:        store.ApprovalKindTaskDispatch,
		TargetAgent: "ops-bot",
		Subject:     "Approve payment-worker rollback",
		PayloadJSON: `{"task_id":"` + task.ID + `","prompt":"rollback"}`,
	})
	if err != nil {
		deps.close()
		t.Fatal(err)
	}
	eff, _, err := deps.store.ReserveEffect(reqCtx, "approval.task_dispatch", "approval:"+apr.ID+":"+apr.TargetFingerprint, `{}`, 3, true)
	if err != nil {
		deps.close()
		t.Fatal(err)
	}
	_, _ = deps.store.FinalizeEffect(reqCtx, eff.ID, store.EffectStatusSucceeded, `{"ok":true}`)
	_ = deps.store.RecordAudit(reqCtx, store.AuditEntry{Actor: "ops-owner", Action: "approval.approve", Target: apr.ID, Status: "ok", Summary: "approved rollback"})
	deps.close()

	for _, ref := range []string{"req-cli-why-1", task.ID, apr.ID, eff.ID} {
		whyOut, whyErr := runCLIForTest(t, "why", "--workspace", ws, ref)
		if whyErr != nil {
			t.Fatalf("xtwin why %s failed: %v\nout=%s", ref, whyErr, whyOut)
		}
		if !strings.Contains(whyOut, task.ID) || !strings.Contains(whyOut, apr.ID) || !strings.Contains(whyOut, eff.ID) || !strings.Contains(whyOut, `"timeline"`) {
			t.Fatalf("xtwin why %s missing correlated causal entities:\n%s", ref, whyOut)
		}
	}
}
