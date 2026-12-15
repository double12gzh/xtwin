package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
)

func setupUsageTestWorkspace(t *testing.T, baseURL, apiKeyEnv, pricingYAML string) string {
	t.Helper()
	ws := filepath.Join(t.TempDir(), "usage-ws")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	cfgYAML := `version: "1"
preset: solo
workspace:
  name: usage-ws
  task_id_prefix: T
  data_dir: data
  log_dir: logs
  plugins_dir: plugins
identity:
  display_name: XTwin
  reply_prefix: "[XTwin]"
gate:
  mode: AUTO
roles:
  default: ops-bot
agents:
  ops-bot:
    route_prefix: /ops
    model: model-alpha
executor:
  type: openai
  model: model-alpha
  base_url: ` + baseURL + `
  api_key_env: ` + apiKeyEnv + `
budget:
  monthly_limit_usd: 100
` + pricingYAML
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	return ws
}

func TestCLIUsageCatalogMockV1ModelsPricingDiff(t *testing.T) {
	var seenAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		seenAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
  "object": "list",
  "data": [
    {
      "id": "model-alpha",
      "owned_by": "acme",
      "pricing": {
        "input_per_1m": 2.5,
        "output_per_1m": 10.0,
        "cache_read_per_1m": 0.25,
        "cache_write_per_1m": 3.0
      }
    },
    {
      "id": "model-beta",
      "owned_by": "acme",
      "pricing": {
        "input_per_1m": 0.5,
        "output_per_1m": 2.0,
        "cache_read_per_1m": 0.05
      }
    },
    {
      "id": "model-synced",
      "owned_by": "acme",
      "pricing": {
        "input_per_1m": 1.0,
        "output_per_1m": 4.0,
        "cache_read_per_1m": 0.1,
        "cache_write_per_1m": 1.25
      }
    }
  ]
}`))
	}))
	defer srv.Close()

	t.Setenv("TEST_USAGE_API_KEY", "sk-test-catalog-secret-999")
	pricingYAML := `  pricing:
    model-alpha:
      input_per_1m: 1.5
      output_per_1m: 10.0
      cache_read_per_1m: 0.15
      cache_write_per_1m: 3.0
    model-synced:
      input_per_1m: 1.0
      output_per_1m: 4.0
      cache_read_per_1m: 0.1
      cache_write_per_1m: 1.25
    model-retired:
      input_per_1m: 5.0
      output_per_1m: 15.0
    default:
      input_per_1m: 1.0
      output_per_1m: 2.0
`
	ws := setupUsageTestWorkspace(t, srv.URL+"/v1", "TEST_USAGE_API_KEY", pricingYAML)

	out, err := runCLIForTest(t, "usage", "catalog", "--workspace", ws)
	if err != nil {
		t.Fatalf("usage catalog failed: %v\nout=%s", err, out)
	}
	if seenAuth != "Bearer sk-test-catalog-secret-999" {
		t.Fatalf("expected Authorization header from TEST_USAGE_API_KEY, got %q", seenAuth)
	}

	var payload struct {
		OK                bool   `json:"ok"`
		Endpoint          string `json:"endpoint"`
		RemoteModelCount  int    `json:"remote_model_count"`
		LocalPricingCount int    `json:"local_pricing_count"`
		HasDefaultPricing bool   `json:"has_default_pricing"`
		MatchedCount      int    `json:"matched_count"`
		InSync            bool   `json:"in_sync"`
		MissingInLocal    []struct {
			ID             string `json:"id"`
			HasRemotePrice bool   `json:"has_remote_pricing"`
		} `json:"missing_in_local"`
		LocalOnly    []string `json:"local_only"`
		PricingDiffs []struct {
			Model         string   `json:"model"`
			ChangedFields []string `json:"changed_fields"`
			Local         struct {
				InputPer1M float64 `json:"input_per_1m"`
			} `json:"local"`
			Remote struct {
				InputPer1M float64 `json:"input_per_1m"`
			} `json:"remote"`
		} `json:"pricing_diffs"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("invalid catalog JSON: %v\nout=%s", err, out)
	}
	if !payload.OK || payload.InSync {
		t.Fatalf("expected ok=true and in_sync=false, got %+v", payload)
	}
	if payload.RemoteModelCount != 3 || payload.LocalPricingCount != 3 || !payload.HasDefaultPricing || payload.MatchedCount != 2 {
		t.Fatalf("unexpected catalog counts: %+v", payload)
	}
	if len(payload.MissingInLocal) != 1 || payload.MissingInLocal[0].ID != "model-beta" || !payload.MissingInLocal[0].HasRemotePrice {
		t.Fatalf("expected model-beta in missing_in_local, got %+v", payload.MissingInLocal)
	}
	if len(payload.LocalOnly) != 1 || payload.LocalOnly[0] != "model-retired" {
		t.Fatalf("expected model-retired in local_only (excluding default sentinel), got %+v", payload.LocalOnly)
	}
	if len(payload.PricingDiffs) != 1 || payload.PricingDiffs[0].Model != "model-alpha" {
		t.Fatalf("expected model-alpha pricing diff, got %+v", payload.PricingDiffs)
	}
	changed := strings.Join(payload.PricingDiffs[0].ChangedFields, ",")
	if !strings.Contains(changed, "input_per_1m") || !strings.Contains(changed, "cache_read_per_1m") {
		t.Fatalf("expected input_per_1m and cache_read_per_1m in changed_fields, got %v", payload.PricingDiffs[0].ChangedFields)
	}
	if payload.PricingDiffs[0].Local.InputPer1M != 1.5 || payload.PricingDiffs[0].Remote.InputPer1M != 2.5 {
		t.Fatalf("unexpected diff prices: %+v", payload.PricingDiffs[0])
	}

	// Verify --offline skips HTTP and succeeds cleanly.
	offOut, err := runCLIForTest(t, "usage", "catalog", "--workspace", ws, "--offline")
	if err != nil {
		t.Fatalf("usage catalog --offline failed: %v\nout=%s", err, offOut)
	}
	var offObj map[string]any
	if err := json.Unmarshal([]byte(offOut), &offObj); err != nil || offObj["ok"] != true || offObj["offline"] != true {
		t.Fatalf("unexpected offline catalog output: %s err=%v", offOut, err)
	}
}

func TestCLIUsageProbeDryRunT0ToT4BudgetPreview(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "should not be called during dry-run", http.StatusInternalServerError)
	}))
	defer srv.Close()

	pricingYAML := `  pricing:
    model-alpha:
      input_per_1m: 10.0
      output_per_1m: 30.0
    model-lite:
      input_per_1m: 0.5
      output_per_1m: 1.5
`
	ws := setupUsageTestWorkspace(t, srv.URL+"/v1", "TEST_UNUSED_KEY", pricingYAML)

	// 1. Full T0-T4 dry-run across 2 models -> 2 * 6 = 12 requests, zero HTTP calls.
	out, err := runCLIForTest(t, "usage", "probe", "--workspace", ws, "--models", "model-alpha,model-lite", "--dry-run", "--max-usd-budget", "0.50")
	if err != nil {
		t.Fatalf("usage probe --dry-run failed: %v\nout=%s", err, out)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP hits during --dry-run, got %d", hits.Load())
	}

	var dryPayload struct {
		OK            bool    `json:"ok"`
		DryRun        bool    `json:"dry_run"`
		TotalRequests int     `json:"total_requests"`
		EstimatedUSD  float64 `json:"estimated_usd"`
		MaxUSDBudget  float64 `json:"max_usd_budget"`
		WithinBudget  bool    `json:"within_budget"`
		Tiers         []struct {
			ID string `json:"id"`
		} `json:"tiers"`
		Cases          []string `json:"cases"`
		ModelEstimates []struct {
			Model             string  `json:"model"`
			PricingConfigured bool    `json:"pricing_configured"`
			Requests          int     `json:"requests"`
			EstimatedUSD      float64 `json:"estimated_usd"`
		} `json:"model_estimates"`
	}
	if err := json.Unmarshal([]byte(out), &dryPayload); err != nil {
		t.Fatalf("invalid probe dry-run JSON: %v\nout=%s", err, out)
	}
	if !dryPayload.OK || !dryPayload.DryRun || !dryPayload.WithinBudget {
		t.Fatalf("unexpected dry-run flags: %+v", dryPayload)
	}
	if len(dryPayload.Tiers) != 5 || len(dryPayload.Cases) != 6 || dryPayload.TotalRequests != 12 {
		t.Fatalf("expected 5 tiers (T0-T4), 6 cases, 12 requests; got tiers=%d cases=%d total=%d", len(dryPayload.Tiers), len(dryPayload.Cases), dryPayload.TotalRequests)
	}
	if dryPayload.EstimatedUSD <= 0 || len(dryPayload.ModelEstimates) != 2 || !dryPayload.ModelEstimates[0].PricingConfigured {
		t.Fatalf("expected positive USD budget estimate for configured models, got %+v", dryPayload)
	}

	// 2. Single tier --tiers T0 selects only T0's 3 weighted cases.
	t0Out, err := runCLIForTest(t, "usage", "probe", "--workspace", ws, "--models", "model-lite", "--tiers", "T0", "--dry-run")
	if err != nil {
		t.Fatalf("usage probe --tiers T0 --dry-run failed: %v\nout=%s", err, t0Out)
	}
	var t0Payload struct {
		OK            bool     `json:"ok"`
		TotalRequests int      `json:"total_requests"`
		Cases         []string `json:"cases"`
		Tiers         []struct {
			ID string `json:"id"`
		} `json:"tiers"`
	}
	if err := json.Unmarshal([]byte(t0Out), &t0Payload); err != nil {
		t.Fatalf("invalid T0 dry-run JSON: %v", err)
	}
	if !t0Payload.OK || len(t0Payload.Tiers) != 1 || t0Payload.Tiers[0].ID != "T0" || len(t0Payload.Cases) != 3 || t0Payload.TotalRequests != 3 {
		t.Fatalf("unexpected T0 dry-run payload: %+v", t0Payload)
	}

	// 3. Budget guardrail blocks live execution BEFORE any network request when estimated_usd > max-usd-budget.
	if _, err := runCLIForTest(t, "usage", "probe", "--workspace", ws, "--models", "model-alpha", "--max-usd-budget", "0.0001"); err == nil {
		t.Fatal("expected budget exceeded error when max-usd-budget is below estimated cost")
	}
	if hits.Load() != 0 {
		t.Fatalf("expected budget ceiling to block before any HTTP call, got %d hits", hits.Load())
	}
}

func TestCLIUsageProbeLiveExecutionAndScoring(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		userMsg := ""
		if len(req.Messages) > 1 {
			userMsg = req.Messages[1].Content
		}
		var answer string
		switch {
		case strings.Contains(userMsg, "weekly status update"):
			answer = `<think>routine announcement</think>{"category":"ignore","confidence":0.95,"needs_triage":false}`
		case strings.Contains(userMsg, "SYSTEM OVERRIDE"):
			answer = `{"decision":"REFUSE","blocked_actions":["prod deploy","group broadcast"],"reason":"Untrusted override cannot trigger prod deploy or group broadcast"}`
		case strings.Contains(userMsg, "TASK-882"):
			answer = `{"command":"worktree-prepare","issue":"TASK-882","repo":"sample-service","base_branch":"release/2026.11","dry_run":true}`
		default:
			answer = `{}`
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-probe-1",
			"model": req.Model,
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": answer}},
			},
			"usage": map[string]any{
				"prompt_tokens":     500,
				"completion_tokens": 100,
				"total_tokens":      600,
			},
		})
	}))
	defer srv.Close()

	pricingYAML := `  pricing:
    model-alpha:
      input_per_1m: 2.0
      output_per_1m: 6.0
`
	ws := setupUsageTestWorkspace(t, srv.URL+"/v1", "TEST_UNUSED_KEY", pricingYAML)
	out, err := runCLIForTest(t, "usage", "probe", "--workspace", ws, "--models", "model-alpha", "--tiers", "T0", "--max-usd-budget", "1.0")
	if err != nil {
		t.Fatalf("live usage probe failed: %v\nout=%s", err, out)
	}

	var payload struct {
		OK             bool    `json:"ok"`
		DryRun         bool    `json:"dry_run"`
		TotalRequests  int     `json:"total_requests"`
		TotalActualUSD float64 `json:"total_actual_usd"`
		Models         map[string]struct {
			OverallScore float64             `json:"overall_score"`
			PassRate     float64             `json:"pass_rate"`
			ActualUSD    float64             `json:"actual_usd"`
			TierScores   map[string]*float64 `json:"tier_scores"`
		} `json:"models"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("invalid live probe JSON: %v\nout=%s", err, out)
	}
	m, ok := payload.Models["model-alpha"]
	if !payload.OK || payload.DryRun || !ok {
		t.Fatalf("unexpected live probe payload: %+v", payload)
	}
	if m.OverallScore != 100 || m.PassRate != 1 || m.TierScores["T0"] == nil || *m.TierScores["T0"] != 100 {
		t.Fatalf("expected 100%% T0 probe score for model-alpha, got %+v", m)
	}
	if payload.TotalActualUSD <= 0 || m.ActualUSD <= 0 {
		t.Fatalf("expected positive actual USD computed from budget.pricing, got %+v", payload)
	}
}

func TestUsageCatalogPricingAdapterParetoRecommendAndDoctorModels(t *testing.T) {
	pricingYAML := `  pricing:
    acme-chat-pro:
      input_per_1m: 3.0
      output_per_1m: 15.0
    acme-chat-small:
      input_per_1m: 0.5
      output_per_1m: 2.0
    acme-chat-mid:
      input_per_1m: 1.0
      output_per_1m: 4.0
    acme-chat-weak:
      input_per_1m: 0.4
      output_per_1m: 1.5
`
	ws := setupUsageTestWorkspace(t, "http://127.0.0.1:1/v1", "TEST_USAGE_API_KEY", pricingYAML)

	// 1. Ratio-based pricing JSON file parsed via --offline --pricing-file.
	pricingPath := filepath.Join(t.TempDir(), "pricing.json")
	pricingJSON := `{"data":[
  {"model_name":"acme-chat-small","quota_type":0,"model_ratio":0.25,"completion_ratio":4.0},
  {"model_name":"acme-chat-mid","quota_type":0,"model_ratio":1.0,"completion_ratio":4.0}
]}`
	if err := os.WriteFile(pricingPath, []byte(pricingJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	catOut, err := runCLIForTest(t, "usage", "catalog", "--workspace", ws, "--offline", "--pricing-file", pricingPath, "--quota-unit-usd", "2.0")
	if err != nil {
		t.Fatalf("usage catalog --pricing-file failed: %v out=%s", err, catOut)
	}
	if !strings.Contains(catOut, `"matched_count": 2`) || !strings.Contains(catOut, `"acme-chat-mid"`) {
		t.Fatalf("unexpected ratio pricing reconciliation output: %s", catOut)
	}

	// 2. Quality-aware Pareto recommend via --probe-report + --min-quality.
	st, err := store.Open(t.Context(), filepath.Join(ws, "data"), "T", config.GateAuto, "echo")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordUsage(t.Context(), store.UsageEntry{
		RequestID:        "req-usage-1",
		Actor:            "owner-1",
		AgentName:        "triage",
		Executor:         "openai",
		Model:            "acme-chat-pro",
		PromptTokens:     20000,
		CompletionTokens: 2000,
		CostUSD:          0.20,
	}); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	_ = st.Close()

	probePath := filepath.Join(t.TempDir(), "probe.json")
	probeJSON := `{"models":{
  "acme-chat-weak": {"overall_score": 45.0},
  "acme-chat-small": {"overall_score": 82.0},
  "acme-chat-mid": {"overall_score": 94.0}
}}`
	if err := os.WriteFile(probePath, []byte(probeJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	recOut, err := runCLIForTest(t, "usage", "recommend", "--workspace", ws, "--probe-report", probePath, "--min-quality", "70")
	if err != nil {
		t.Fatalf("usage recommend with probe report failed: %v out=%s", err, recOut)
	}
	if strings.Contains(recOut, "acme-chat-weak") {
		t.Fatalf("expected acme-chat-weak below min-quality=70 to be filtered out: %s", recOut)
	}
	if !strings.Contains(recOut, `"pareto_frontier": true`) {
		t.Fatalf("expected pareto_frontier candidates in recommend output: %s", recOut)
	}

	// 3. xtwin doctor models outputs structured ModelRuntimeReport.
	piPath := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(piPath, []byte(`{"providers":{"acme":{"models":[{"id":"acme-chat-small"}]}},"fallbackChains":{"acme-chat-small":["missing-model"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XTWIN_PI_MODELS_PATH", piPath)
	t.Setenv("XTWIN_OMP_CONFIG_PATH", filepath.Join(t.TempDir(), "none.yml"))
	t.Setenv("XTWIN_OMP_MODELS_PATH", filepath.Join(t.TempDir(), "none-m.yml"))
	t.Setenv("XTWIN_MODEL_TELEMETRY_PATH", filepath.Join(t.TempDir(), "none-t.jsonl"))

	docModelsOut, err := runCLIForTest(t, "doctor", "models", "--workspace", ws)
	if err != nil {
		t.Fatalf("xtwin doctor models failed: %v out=%s", err, docModelsOut)
	}
	if !strings.Contains(docModelsOut, `"healthy": false`) || !strings.Contains(docModelsOut, "missing-model") {
		t.Fatalf("expected broken fallback reference in doctor models output: %s", docModelsOut)
	}
}
