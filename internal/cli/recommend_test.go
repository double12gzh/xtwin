package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/double12gzh/xtwin/internal/store"
)

func TestCLIUsageRecommendCacheAwareParetoSimulation(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "rec-ws")
	if _, err := runCLIForTest(t, "init", "--preset", "solo", "--dir", ws); err != nil {
		t.Fatalf("init failed: %v", err)
	}

	cfgYAML := `version: "1"
preset: team
workspace:
  name: rec-ws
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
    model: premium-reasoner
executor:
  type: echo
  model: premium-reasoner
budget:
  monthly_limit_usd: 100
  pricing:
    premium-reasoner:
      input_per_1m: 15.0
      output_per_1m: 75.0
      cache_read_per_1m: 1.5
      cache_write_per_1m: 18.75
    balanced-coder:
      input_per_1m: 3.0
      output_per_1m: 15.0
      cache_read_per_1m: 0.3
      cache_write_per_1m: 3.75
    fast-lite:
      input_per_1m: 0.5
      output_per_1m: 2.0
      cache_read_per_1m: 0.05
      cache_write_per_1m: 0.6
`
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(context.Background(), filepath.Join(ws, "data"), "T", "AUTO", "echo")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if err := st.RecordUsage(context.Background(), store.UsageEntry{
			RequestID:           "req-rec",
			Actor:               "u1",
			AgentName:           "ops-bot",
			Executor:            "openai",
			Model:               "premium-reasoner",
			PromptTokens:        20000,
			CompletionTokens:    1000,
			CacheReadTokens:     16000, // 80% empirical cache-read hit ratio!
			CacheCreationTokens: 1000,
			TotalTokens:         21000,
			CostUSD:             0.16275,
			CreatedAt:           "2026-09-10T10:00:00Z",
		}); err != nil {
			t.Fatal(err)
		}
	}
	_ = st.Close()

	out, err := runCLIForTest(t, "usage", "recommend", "--workspace", ws, "--month", "2026-09")
	if err != nil {
		t.Fatalf("usage recommend failed: %v\nout=%s", err, out)
	}
	var payload struct {
		OK              bool   `json:"ok"`
		Month           string `json:"month"`
		Recommendations []struct {
			AgentName      string  `json:"agent_name"`
			CurrentModel   string  `json:"current_model"`
			Calls          int     `json:"calls"`
			CacheReadRatio float64 `json:"cache_read_ratio"`
			ActualCostUSD  float64 `json:"actual_cost_usd"`
			CheaperModels  []struct {
				Model                string  `json:"model"`
				SimulatedCostPerCall float64 `json:"simulated_cost_per_call_usd"`
				SimulatedTotalUSD    float64 `json:"simulated_total_usd"`
				SavingsUSD           float64 `json:"savings_usd"`
				SavingsPercent       float64 `json:"savings_percent"`
			} `json:"cheaper_models"`
		} `json:"recommendations"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil || !payload.OK || len(payload.Recommendations) != 1 {
		t.Fatalf("unexpected usage recommend payload: %+v out=%s err=%v", payload, out, err)
	}
	rec := payload.Recommendations[0]
	if rec.AgentName != "ops-bot" || rec.Calls != 4 || rec.CacheReadRatio < 0.79 || rec.CacheReadRatio > 0.81 {
		t.Fatalf("unexpected empirical profile for ops-bot: %+v", rec)
	}
	if len(rec.CheaperModels) < 2 || rec.CheaperModels[0].Model != "fast-lite" || rec.CheaperModels[0].SavingsUSD <= 0 {
		t.Fatalf("expected Pareto-cheaper alternatives sorted by lowest simulated cost (fast-lite first), got %+v", rec.CheaperModels)
	}
}
