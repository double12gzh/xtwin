package cli

import (
	"math"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type modelCostCandidate struct {
	Model                   string  `json:"model"`
	SimulatedCostPerCallUSD float64 `json:"simulated_cost_per_call_usd"`
	SimulatedTotalUSD       float64 `json:"simulated_total_usd"`
	SavingsUSD              float64 `json:"savings_usd"`
	SavingsPercent          float64 `json:"savings_percent"`
}

type agentCostRecommendation struct {
	AgentName              string               `json:"agent_name"`
	CurrentModel           string               `json:"current_model"`
	Calls                  int                  `json:"calls"`
	AvgPromptTokens        int                  `json:"avg_prompt_tokens"`
	AvgCompletionTokens    int                  `json:"avg_completion_tokens"`
	CacheReadRatio         float64              `json:"cache_read_ratio"`
	ActualCostUSD          float64              `json:"actual_cost_usd"`
	BaselineCostPerCallUSD float64              `json:"baseline_cost_per_call_usd"`
	RecommendedModel       string               `json:"recommended_model,omitempty"`
	CheaperModels          []modelCostCandidate `json:"cheaper_models"`
}

func (a *app) newUsageRecommendCmd() *cobra.Command {
	var month string
	cmd := &cobra.Command{
		Use:   "recommend",
		Short: "Simulate cache-aware per-agent model costs across budget.pricing and recommend Pareto-cheaper models",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			rt, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer rt.close()

			ym := strings.TrimSpace(month)
			if ym == "" {
				ym = time.Now().UTC().Format("2006-01")
			}
			profiles, err := rt.store.AgentUsageProfiles(ctx, ym)
			if err != nil {
				return err
			}
			recs := computeUsageRecommendations(rt.cfg, profiles)
			return response.OK(ctx, map[string]any{
				"workspace":       rt.cfg.Workspace.Name,
				"month":           ym,
				"pricing_models":  len(rt.cfg.Budget.Pricing),
				"agent_count":     len(recs),
				"recommendations": recs,
			})
		},
	}
	cmd.Flags().StringVar(&month, "month", "", "Target UTC month in YYYY-MM format (defaults to current month)")
	return cmd
}

func computeUsageRecommendations(cfg *config.Config, profiles []store.AgentUsageProfile) []agentCostRecommendation {
	out := make([]agentCostRecommendation, 0, len(profiles))
	if cfg == nil || len(profiles) == 0 {
		return out
	}

	modelNames := make([]string, 0, len(cfg.Budget.Pricing))
	for m := range cfg.Budget.Pricing {
		trimmed := strings.TrimSpace(m)
		if trimmed == "" || strings.EqualFold(trimmed, "default") {
			continue
		}
		modelNames = append(modelNames, trimmed)
	}
	sort.Strings(modelNames)

	for _, p := range profiles {
		if p.Calls <= 0 {
			continue
		}
		curModel := strings.TrimSpace(p.PrimaryModel)
		if ag, ok := cfg.Agents[p.AgentName]; ok && strings.TrimSpace(ag.Model) != "" {
			curModel = strings.TrimSpace(ag.Model)
		}
		if curModel == "" {
			curModel = strings.TrimSpace(cfg.Executor.Model)
		}

		cacheRatio := 0.0
		if p.TotalPromptTokens > 0 {
			cacheRatio = float64(p.TotalCacheReadTokens) / float64(p.TotalPromptTokens)
			if cacheRatio < 0 {
				cacheRatio = 0
			}
			if cacheRatio > 1 {
				cacheRatio = 1
			}
		}

		simCacheRead := int(math.Round(float64(p.TotalPromptTokens) * cacheRatio))
		usageTotal := &sdk.UsageMetrics{
			PromptTokens:        p.TotalPromptTokens,
			CompletionTokens:    p.TotalCompletionTokens,
			CacheReadTokens:     simCacheRead,
			CacheCreationTokens: p.TotalCacheCreationTokens,
			TotalTokens:         p.TotalPromptTokens + p.TotalCompletionTokens,
		}

		baselineTotal := p.ActualCostUSD
		if curModel != "" {
			if simCur := cfg.Budget.CalculateCost(curModel, usageTotal); simCur > 0 && baselineTotal <= 0 {
				baselineTotal = simCur
			}
		}
		baselinePerCall := baselineTotal / float64(p.Calls)

		cheaper := make([]modelCostCandidate, 0, len(modelNames))
		for _, candModel := range modelNames {
			if strings.EqualFold(candModel, curModel) {
				continue
			}
			simTotal := cfg.Budget.CalculateCost(candModel, usageTotal)
			if baselineTotal > 0 && simTotal+1e-9 < baselineTotal {
				savings := baselineTotal - simTotal
				pct := (savings / baselineTotal) * 100.0
				cheaper = append(cheaper, modelCostCandidate{
					Model:                   candModel,
					SimulatedCostPerCallUSD: roundCost6(simTotal / float64(p.Calls)),
					SimulatedTotalUSD:       roundCost6(simTotal),
					SavingsUSD:              roundCost6(savings),
					SavingsPercent:          math.Round(pct*100) / 100,
				})
			}
		}
		sort.Slice(cheaper, func(i, j int) bool {
			if cheaper[i].SimulatedTotalUSD != cheaper[j].SimulatedTotalUSD {
				return cheaper[i].SimulatedTotalUSD < cheaper[j].SimulatedTotalUSD
			}
			return cheaper[i].Model < cheaper[j].Model
		})

		recModel := ""
		if len(cheaper) > 0 {
			recModel = cheaper[0].Model
		}
		out = append(out, agentCostRecommendation{
			AgentName:              p.AgentName,
			CurrentModel:           curModel,
			Calls:                  p.Calls,
			AvgPromptTokens:        p.TotalPromptTokens / p.Calls,
			AvgCompletionTokens:    p.TotalCompletionTokens / p.Calls,
			CacheReadRatio:         math.Round(cacheRatio*10000) / 10000,
			ActualCostUSD:          roundCost6(p.ActualCostUSD),
			BaselineCostPerCallUSD: roundCost6(baselinePerCall),
			RecommendedModel:       recModel,
			CheaperModels:          cheaper,
		})
	}
	return out
}

func roundCost6(v float64) float64 {
	return math.Round(v*1_000_000) / 1_000_000
}
