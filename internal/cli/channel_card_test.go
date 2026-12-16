package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestChannelTargetListAndResolve(t *testing.T) {
	ws := t.TempDir()
	mustWriteWSFile(t, filepath.Join(ws, "config.yaml"), `version: "1"
preset: team
roles:
  default: triage
agents:
  triage:
    description: Triage agent
executor:
  type: echo
channels:
  dingtalk_broadcast:
    enabled: false
    webhook_url: https://example.com/hook?access_token=super-secret-top
    secret: SEC_TOP_SECRET
    targets:
      ops:
        group_name: Ops Group
        conversation_id: cid_ops_1
        route: triage
        services:
          - api-gateway
          - worker-svc
        tags:
          - release
        delivery_mode: card
        webhook_url: https://example.com/hook?access_token=super-secret-ops
        secret: SEC_OPS_SECRET
      qa:
        group_name: QA Group
        conversation_id: cid_qa_1
        services:
          - billing
        tags:
          - qa
          - release
        delivery_mode: webhook
`)

	// 1. Target list shows both targets with sanitized booleans and never leaks secrets/URLs.
	listOut, err := runCLIForTest(t, "channel", "target", "list", "--workspace", ws)
	if err != nil {
		t.Fatalf("channel target list failed: %v\nout=%s", err, listOut)
	}
	if strings.Contains(listOut, "super-secret") || strings.Contains(listOut, "SEC_OPS_SECRET") || strings.Contains(listOut, "SEC_TOP_SECRET") {
		t.Fatalf("target list leaked webhook URL or secret:\n%s", listOut)
	}
	var listResp map[string]any
	if err := json.Unmarshal([]byte(listOut), &listResp); err != nil {
		t.Fatalf("invalid list JSON: %v\nout=%s", err, listOut)
	}
	if listResp["count"] != float64(2) {
		t.Fatalf("expected 2 targets, got %#v", listResp)
	}

	// 2. Service resolve matches exact and prefix/substring pattern (api-gateway-v2 -> api-gateway -> ops).
	resOut, err := runCLIForTest(t, "channel", "target", "resolve", "--workspace", ws, "--service", "api-gateway-v2")
	if err != nil {
		t.Fatalf("channel target resolve failed: %v\nout=%s", err, resOut)
	}
	if strings.Contains(resOut, "super-secret") || strings.Contains(resOut, "SEC_") {
		t.Fatalf("target resolve leaked webhook URL or secret:\n%s", resOut)
	}
	var resResp map[string]any
	if err := json.Unmarshal([]byte(resOut), &resResp); err != nil {
		t.Fatalf("invalid resolve JSON: %v\nout=%s", err, resOut)
	}
	if resResp["matched"] != true || resResp["count"] != float64(1) || !strings.Contains(resOut, `"key": "ops"`) || !strings.Contains(resOut, `"delivery_mode": "card"`) {
		t.Fatalf("unexpected resolve response:\n%s", resOut)
	}
}

func TestChannelCardStateOnlySessionLifecycle(t *testing.T) {
	ws := t.TempDir()
	mustWriteWSFile(t, filepath.Join(ws, "config.yaml"), `version: "1"
preset: solo
roles:
  default: assistant
agents:
  assistant:
    description: Assistant
executor:
  type: echo
`)

	// 1. Create state-only session.
	outCreate, err := runCLIForTest(t, "channel", "card", "create",
		"--workspace", ws,
		"--state-only",
		"--correlation-key", "release:acme-api:dev",
		"--target", "cid_ops_1",
		"--surface-id", "surf_acme_1",
		"--title", "Deploy #R100",
		"--body", "Preparing...",
		"--metadata-json", `{"release_id":"R100","version":"v2.0.0"}`,
	)
	if err != nil {
		t.Fatalf("card create --state-only failed: %v\nout=%s", err, outCreate)
	}
	if !strings.Contains(outCreate, `"correlation_key": "release:acme-api:dev"`) {
		t.Fatalf("unexpected create output:\n%s", outCreate)
	}

	// 2. Get by correlation key.
	outGet, err := runCLIForTest(t, "channel", "card", "get",
		"--workspace", ws,
		"--correlation-key", "release:acme-api:dev",
	)
	if err != nil {
		t.Fatalf("card get failed: %v\nout=%s", err, outGet)
	}
	var getResp struct {
		OK      bool `json:"ok"`
		Found   bool `json:"found"`
		Session struct {
			CorrelationKey string `json:"correlation_key"`
			MetadataJSON   string `json:"metadata_json"`
		} `json:"session"`
	}
	if err := json.Unmarshal([]byte(outGet), &getResp); err != nil {
		t.Fatalf("invalid get JSON: %v\nout=%s", err, outGet)
	}
	if !getResp.OK || !getResp.Found || !strings.Contains(getResp.Session.MetadataJSON, `"R100"`) {
		t.Fatalf("unexpected get response: %+v\nout=%s", getResp, outGet)
	}

	// 3. List with prefix filter.
	outList, err := runCLIForTest(t, "channel", "card", "list",
		"--workspace", ws,
		"--prefix", "release:",
	)
	if err != nil {
		t.Fatalf("card list failed: %v\nout=%s", err, outList)
	}
	if !strings.Contains(outList, `"count": 1`) {
		t.Fatalf("unexpected list output:\n%s", outList)
	}

	// 4. Close state-only session.
	outClose, err := runCLIForTest(t, "channel", "card", "close",
		"--workspace", ws,
		"--state-only",
		"--correlation-key", "release:acme-api:dev",
		"--status", "finish",
		"--metadata-json", `{"release_id":"R100","final":true}`,
	)
	if err != nil {
		t.Fatalf("card close --state-only failed: %v\nout=%s", err, outClose)
	}
	var closeResp struct {
		OK      bool   `json:"ok"`
		Status  string `json:"status"`
		Session struct {
			MetadataJSON string `json:"metadata_json"`
		} `json:"session"`
	}
	if err := json.Unmarshal([]byte(outClose), &closeResp); err != nil {
		t.Fatalf("invalid close JSON: %v\nout=%s", err, outClose)
	}
	if !closeResp.OK || closeResp.Status != "finish" || !strings.Contains(closeResp.Session.MetadataJSON, `"final":true`) {
		t.Fatalf("unexpected close response: %+v\nout=%s", closeResp, outClose)
	}

	// 5. Create another open session and verify --meta, --open-only, and --latest.
	if out2, err := runCLIForTest(t, "channel", "card", "create",
		"--workspace", ws,
		"--state-only",
		"--correlation-key", "batch:R200",
		"--status", "processing",
		"--title", "Deploy #R200",
		"--body", "Running...",
		"--metadata-json", `{"release_id":"R200","env_id":"test","service":"sample-service"}`,
	); err != nil {
		t.Fatalf("card create R200 failed: %v\nout=%s", err, out2)
	}
	outMeta, err := runCLIForTest(t, "channel", "card", "list",
		"--workspace", ws,
		"--prefix", "batch:",
		"--meta", "env_id=test",
		"--meta", "service=sample-service",
		"--open-only",
		"--latest",
	)
	if err != nil {
		t.Fatalf("card list --meta/--open-only/--latest failed: %v\nout=%s", err, outMeta)
	}
	var metaResp struct {
		OK     bool `json:"ok"`
		Count  int  `json:"count"`
		Latest *struct {
			CorrelationKey string `json:"correlation_key"`
		} `json:"latest"`
	}
	if err := json.Unmarshal([]byte(outMeta), &metaResp); err != nil {
		t.Fatalf("invalid meta list JSON: %v\nout=%s", err, outMeta)
	}
	if !metaResp.OK || metaResp.Count != 1 || metaResp.Latest == nil || metaResp.Latest.CorrelationKey != "batch:R200" {
		t.Fatalf("unexpected meta/open-only/latest response: %+v\nout=%s", metaResp, outMeta)
	}
}
