package cli

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/internal/store"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

type modelCostCandidate struct {
	Model                   string   `json:"model"`
	SimulatedCostPerCallUSD float64  `json:"simulated_cost_per_call_usd"`
	SimulatedTotalUSD       float64  `json:"simulated_total_usd"`
	SavingsUSD              float64  `json:"savings_usd"`
	SavingsPercent          float64  `json:"savings_percent"`
	QualityScore            *float64 `json:"quality_score,omitempty"`
	ParetoFrontier          bool     `json:"pareto_frontier,omitempty"`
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
	var (
		month           string
		probeReportPath string
		minQuality      float64
	)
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

			var qualityByModel map[string]float64
			if strings.TrimSpace(probeReportPath) != "" {
				qualityByModel, err = loadProbeQualityScores(probeReportPath)
				if err != nil {
					return err
				}
			}

			ym := strings.TrimSpace(month)
			if ym == "" {
				ym = time.Now().UTC().Format("2006-01")
			}
			profiles, err := rt.store.AgentUsageProfiles(ctx, ym)
			if err != nil {
				return err
			}
			recs := computeUsageRecommendations(rt.cfg, profiles, qualityByModel, minQuality)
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
	cmd.Flags().StringVar(&probeReportPath, "probe-report", "", "Optional JSON output path from 'xtwin usage probe' to compute cost-quality Pareto frontier")
	cmd.Flags().Float64Var(&minQuality, "min-quality", 0, "Optional minimum probe overall_score filter (when --probe-report is supplied)")
	return cmd
}

func loadProbeQualityScores(path string) (map[string]float64, error) {
	raw, err := os.ReadFile(strings.TrimSpace(path))
	if err != nil {
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("failed reading --probe-report %q: %v", path, err))
	}
	var payload struct {
		Models map[string]struct {
			OverallScore float64 `json:"overall_score"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid probe report JSON %q: %v", path, err))
	}
	out := make(map[string]float64, len(payload.Models))
	for name, m := range payload.Models {
		trimmed := strings.TrimSpace(name)
		if trimmed != "" {
			out[strings.ToLower(trimmed)] = m.OverallScore
		}
	}
	return out, nil
}

func computeUsageRecommendations(
	cfg *config.Config,
	profiles []store.AgentUsageProfile,
	qualityByModel map[string]float64,
	minQuality float64,
) []agentCostRecommendation {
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
			var qPtr *float64
			if len(qualityByModel) > 0 {
				if q, ok := qualityByModel[strings.ToLower(candModel)]; ok {
					if q+1e-9 < minQuality {
						continue
					}
					qVal := math.Round(q*10) / 10
					qPtr = &qVal
				} else if minQuality > 0 {
					continue
				}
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
					QualityScore:            qPtr,
				})
			}
		}
		if len(qualityByModel) > 0 {
			markParetoFrontierCandidates(cheaper)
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

func markParetoFrontierCandidates(cands []modelCostCandidate) {
	for i := range cands {
		if cands[i].QualityScore == nil {
			continue
		}
		dominated := false
		qi := *cands[i].QualityScore
		ci := cands[i].SimulatedTotalUSD
		for j := range cands {
			if i == j || cands[j].QualityScore == nil {
				continue
			}
			qj := *cands[j].QualityScore
			cj := cands[j].SimulatedTotalUSD
			if cj <= ci+1e-9 && qj >= qi-1e-9 && (cj < ci-1e-9 || qj > qi+1e-9) {
				dominated = true
				break
			}
		}
		cands[i].ParetoFrontier = !dominated
	}
}
