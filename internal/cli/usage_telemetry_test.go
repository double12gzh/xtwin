package cli

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseTieredExprAndDetailedPricingPayload(t *testing.T) {
	payload := `{
  "group_ratio": {
    "default": 1.0,
    "vip": 0.5
  },
  "data": [
    {
      "model_name": "model-tiered",
      "billing_mode": "tiered_expr",
      "billing_expr": "tier(\"long\", p*4 + c*16 + cr*0.4) | tier(\"standard\", p*2 + c*8 + cr*0.2 + cc*2.5)",
      "enable_groups": ["default", "vip"]
    },
    {
      "model_name": "model-ratio",
      "quota_type": 0,
      "model_ratio": 1.5,
      "completion_ratio": 4.0,
      "cache_ratio": 0.1,
      "create_cache_ratio": 1.25
    },
    {
      "model_name": "model-per-req",
      "quota_type": 1,
      "model_price": 0.04
    }
  ]
}`
	entries, err := parseGenericPricingPayloadDetailed([]byte(payload), 2.0, "default")
	if err != nil {
		t.Fatalf("parseGenericPricingPayloadDetailed failed: %v", err)
	}
	tiered, ok := entries["model-tiered"]
	if !ok {
		t.Fatalf("missing model-tiered in %+v", entries)
	}
	if tiered.BillingMode != "tiered_expr" {
		t.Fatalf("expected billing_mode=tiered_expr, got %q", tiered.BillingMode)
	}
	if tiered.Pricing.InputPer1M != 2.0 || tiered.Pricing.OutputPer1M != 8.0 || tiered.Pricing.CacheReadPer1M != 0.2 || tiered.Pricing.CacheWritePer1M != 2.5 {
		t.Fatalf("unexpected standard tier pricing: %+v", tiered.Pricing)
	}
	if len(tiered.TieredRates) != 2 || tiered.TieredRates["long"].InputPer1M != 4.0 {
		t.Fatalf("unexpected tiered_rates: %+v", tiered.TieredRates)
	}

	ratioEntry := entries["model-ratio"]
	if ratioEntry.Pricing.InputPer1M != 3.0 || ratioEntry.Pricing.OutputPer1M != 12.0 || ratioEntry.Pricing.CacheReadPer1M != 0.3 || ratioEntry.Pricing.CacheWritePer1M != 3.75 {
		t.Fatalf("unexpected ratio pricing: %+v", ratioEntry.Pricing)
	}

	perReq := entries["model-per-req"]
	if perReq.BillingMode != "per_request" || perReq.PerRequestUSD == nil || *perReq.PerRequestUSD != 0.04 {
		t.Fatalf("unexpected per-request entry: %+v", perReq)
	}

	vipEntries, err := parseGenericPricingPayloadDetailed([]byte(payload), 2.0, "vip")
	if err != nil {
		t.Fatalf("vip parse failed: %v", err)
	}
	if vipEntries["model-tiered"].Pricing.InputPer1M != 1.0 {
		t.Fatalf("expected vip group_ratio 0.5 to halve input rate to 1.0, got %+v", vipEntries["model-tiered"].Pricing)
	}
	if vipEntries["model-per-req"].PerRequestUSD == nil || *vipEntries["model-per-req"].PerRequestUSD != 0.02 {
		t.Fatalf("expected vip per_request_usd=0.02, got %+v", vipEntries["model-per-req"])
	}
}

func TestCLIUsageCatalogTieredPricingFileAndGroup(t *testing.T) {
	ws := setupUsageTestWorkspace(t, "http://127.0.0.1:9", "TEST_USAGE_API_KEY", "")
	pricingPath := filepath.Join(t.TempDir(), "pricing.json")
	rawPricing := `{
  "group_ratio": {"default": 1.0, "team": 0.8},
  "data": [
    {
      "model_name": "acme-tiered",
      "billing_mode": "tiered_expr",
      "billing_expr": "tier(\"standard\", p*2.5 + c*10 + cr*0.25)"
    }
  ]
}`
	if err := os.WriteFile(pricingPath, []byte(rawPricing), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := runCLIForTest(t, "usage", "catalog", "--workspace", ws, "--offline", "--pricing-file", pricingPath, "--group", "team")
	if err != nil {
		t.Fatalf("usage catalog failed: %v\nout=%s", err, out)
	}
	var env struct {
		OK           bool                 `json:"ok"`
		RemoteModels []remoteCatalogModel `json:"remote_models"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if !env.OK || len(env.RemoteModels) != 1 {
		t.Fatalf("unexpected catalog output: %+v", env)
	}
	m := env.RemoteModels[0]
	if m.BillingMode != "tiered_expr" || m.RemotePricing == nil || m.RemotePricing.InputPer1M != 2.0 || m.RemotePricing.OutputPer1M != 8.0 {
		t.Fatalf("unexpected tiered model in catalog: %+v", m)
	}
}

func TestCLIUsageTelemetryExternalJSONL(t *testing.T) {
	ws := setupUsageTestWorkspace(t, "http://127.0.0.1:9", "TEST_USAGE_API_KEY", `  pricing:
    model-alpha:
      input_per_1m: 2.0
      output_per_1m: 8.0
      cache_read_per_1m: 0.2
      cache_write_per_1m: 2.5
`)

	tmpDir := t.TempDir()
	now := time.Now().UTC()
	recent1 := now.Add(-2 * time.Hour).Format(time.RFC3339)
	recent2 := now.Add(-1 * time.Hour).Format(time.RFC3339)
	old := now.Add(-45 * 24 * time.Hour).Format(time.RFC3339)

	jsonlContent := "" +
		`{"t":"` + recent1 + `","provider":"acme-gw","host":"gw.example.com","req":"acme-gw/model-alpha","model":"acme-gw/model-alpha","agent":"coder","status":200,"in":1000,"out":500,"cache_read":4000,"cache_write":0,"ms":1000,"served":"model-alpha-v1"}` + "\n" +
		`{"t":"` + recent2 + `","provider":"other","host":"gw.example.com","req":"acme-gw/model-alpha","model":"model-alpha","agent":"reviewer","status":429,"in":200,"out":0,"cache_read":0,"cache_write":0,"ms":3000}` + "\n" +
		`{"t":"` + old + `","provider":"acme-gw","host":"gw.example.com","model":"model-alpha","agent":"coder","status":200,"in":9999,"out":9999,"ms":500}` + "\n" +
		`{"t":"` + recent2 + `","provider":"ignored-gw","host":"other.example.org","model":"model-beta","agent":"coder","status":200,"in":500,"out":500,"ms":500}` + "\n" +
		"not-json-line\n"

	jsonlPath := filepath.Join(tmpDir, "usage.jsonl")
	if err := os.WriteFile(jsonlPath, []byte(jsonlContent), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := runCLIForTest(t, "usage", "telemetry",
		"--workspace", ws,
		"--jsonl", jsonlPath,
		"--days", "30",
		"--provider", "acme-gw",
		"--host-contains", "gw.example.com",
	)
	if err != nil {
		t.Fatalf("usage telemetry failed: %v\nout=%s", err, out)
	}

	var env struct {
		OK                bool                            `json:"ok"`
		Exists            bool                            `json:"exists"`
		TotalCalls        int                             `json:"total_calls"`
		TotalEstimatedUSD float64                         `json:"total_estimated_usd"`
		Models            map[string]telemetryModelReport `json:"models"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if !env.OK || !env.Exists || env.TotalCalls != 2 {
		t.Fatalf("unexpected telemetry envelope: %+v", env)
	}
	m, ok := env.Models["model-alpha"]
	if !ok {
		t.Fatalf("missing model-alpha in %+v", env.Models)
	}
	if m.Calls != 2 || m.OKCalls != 1 || m.ErrorCodes["429"] != 1 {
		t.Fatalf("unexpected call/error counts: %+v", m)
	}
	if math.Abs(m.CacheHitRate-4000.0/5200.0) > 0.001 {
		t.Fatalf("unexpected cache_hit_rate: %+v", m.CacheHitRate)
	}
	if m.P50MS != 2000.0 || m.P95MS != 2900.0 {
		t.Fatalf("unexpected latency percentiles: p50=%v p95=%v", m.P50MS, m.P95MS)
	}
	if m.EstimatedUSD == nil || *m.EstimatedUSD <= 0 {
		t.Fatalf("expected non-zero estimated_usd, got %+v", m.EstimatedUSD)
	}

	// Custom field map + missing file checks.
	customJSONL := filepath.Join(tmpDir, "custom.jsonl")
	if err := os.WriteFile(customJSONL, []byte(`{"ts":"`+recent1+`","mdl":"model-alpha","who":"ops-bot","code":200,"pt":500,"ct":250,"lat":420}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fieldMapPath := filepath.Join(tmpDir, "fields.yaml")
	fieldMapYAML := "timestamp: ts\nmodel: mdl\nagent: who\nstatus: code\ninput_tokens: pt\noutput_tokens: ct\nlatency_ms: lat\n"
	if err := os.WriteFile(fieldMapPath, []byte(fieldMapYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	customOut, err := runCLIForTest(t, "usage", "telemetry", "--workspace", ws, "--jsonl", customJSONL, "--field-map", fieldMapPath)
	if err != nil {
		t.Fatalf("custom field-map telemetry failed: %v", err)
	}
	var customEnv struct {
		OK         bool                            `json:"ok"`
		TotalCalls int                             `json:"total_calls"`
		Clients    map[string]int                  `json:"clients"`
		Models     map[string]telemetryModelReport `json:"models"`
	}
	if err := json.Unmarshal([]byte(customOut), &customEnv); err != nil {
		t.Fatalf("unmarshal custom failed: %v", err)
	}
	if !customEnv.OK || customEnv.TotalCalls != 1 || customEnv.Clients["ops-bot"] != 1 || customEnv.Models["model-alpha"].P50MS != 420 {
		t.Fatalf("unexpected custom field-map output: %+v", customEnv)
	}

	missingOut, err := runCLIForTest(t, "usage", "telemetry", "--workspace", ws, "--jsonl", filepath.Join(tmpDir, "does-not-exist.jsonl"))
	if err != nil {
		t.Fatalf("missing jsonl should succeed with exists=false, got err: %v", err)
	}
	var missingEnv struct {
		OK         bool `json:"ok"`
		Exists     bool `json:"exists"`
		TotalCalls int  `json:"total_calls"`
	}
	if err := json.Unmarshal([]byte(missingOut), &missingEnv); err != nil {
		t.Fatalf("unmarshal missing failed: %v", err)
	}
	if !missingEnv.OK || missingEnv.Exists || missingEnv.TotalCalls != 0 {
		t.Fatalf("unexpected missing file result: %+v", missingEnv)
	}
}
