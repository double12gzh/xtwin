package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/response"
)

const (
	telemetryMaxLineBytes   = 2 << 20
	telemetryTopClientsMax  = 10
	telemetryModelTopMax    = 5
	telemetryDefaultDays    = 30
	telemetryTokensPer1M    = 1_000_000.0
	telemetryMillisPerSec   = 1000.0
	telemetrySuccessStatus  = 200
	telemetryDefaultQuotaUS = 2.0
)

// telemetryFieldMap maps logical usage fields to JSONL keys in an external gateway log.
type telemetryFieldMap struct {
	Timestamp        string `json:"timestamp" yaml:"timestamp"`
	Model            string `json:"model" yaml:"model"`
	RequestModel     string `json:"request_model" yaml:"request_model"`
	Provider         string `json:"provider" yaml:"provider"`
	Host             string `json:"host" yaml:"host"`
	Agent            string `json:"agent" yaml:"agent"`
	Status           string `json:"status" yaml:"status"`
	InputTokens      string `json:"input_tokens" yaml:"input_tokens"`
	OutputTokens     string `json:"output_tokens" yaml:"output_tokens"`
	CacheReadTokens  string `json:"cache_read_tokens" yaml:"cache_read_tokens"`
	CacheWriteTokens string `json:"cache_write_tokens" yaml:"cache_write_tokens"`
	LatencyMS        string `json:"latency_ms" yaml:"latency_ms"`
	Served           string `json:"served" yaml:"served"`
}

func defaultTelemetryFieldMap() telemetryFieldMap {
	return telemetryFieldMap{
		Timestamp:        "t",
		Model:            "model",
		RequestModel:     "req",
		Provider:         "provider",
		Host:             "host",
		Agent:            "agent",
		Status:           "status",
		InputTokens:      "in",
		OutputTokens:     "out",
		CacheReadTokens:  "cache_read",
		CacheWriteTokens: "cache_write",
		LatencyMS:        "ms",
		Served:           "served",
	}
}

func loadTelemetryFieldMap(path string) (telemetryFieldMap, error) {
	fm := defaultTelemetryFieldMap()
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return fm, nil
	}
	raw, err := os.ReadFile(trimmed)
	if err != nil {
		return fm, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("failed reading --field-map %q: %v", trimmed, err))
	}
	var override telemetryFieldMap
	if err := yaml.Unmarshal(raw, &override); err != nil {
		return fm, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid --field-map %q: %v", trimmed, err))
	}
	applyNonEmpty := func(dst *string, src string) {
		if v := strings.TrimSpace(src); v != "" {
			*dst = v
		}
	}
	applyNonEmpty(&fm.Timestamp, override.Timestamp)
	applyNonEmpty(&fm.Model, override.Model)
	applyNonEmpty(&fm.RequestModel, override.RequestModel)
	applyNonEmpty(&fm.Provider, override.Provider)
	applyNonEmpty(&fm.Host, override.Host)
	applyNonEmpty(&fm.Agent, override.Agent)
	applyNonEmpty(&fm.Status, override.Status)
	applyNonEmpty(&fm.InputTokens, override.InputTokens)
	applyNonEmpty(&fm.OutputTokens, override.OutputTokens)
	applyNonEmpty(&fm.CacheReadTokens, override.CacheReadTokens)
	applyNonEmpty(&fm.CacheWriteTokens, override.CacheWriteTokens)
	applyNonEmpty(&fm.LatencyMS, override.LatencyMS)
	applyNonEmpty(&fm.Served, override.Served)
	return fm, nil
}

type telemetryObservedMix struct {
	In         float64 `json:"in"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
	Out        float64 `json:"out"`
}

type telemetryModelReport struct {
	Calls               int                  `json:"calls"`
	OKCalls             int                  `json:"ok_calls"`
	SuccessRate         float64              `json:"success_rate"`
	ErrorCodes          map[string]int       `json:"error_codes"`
	InTokens            int64                `json:"in_tokens"`
	CacheReadTokens     int64                `json:"cache_read_tokens"`
	CacheWriteTokens    int64                `json:"cache_write_tokens"`
	OutTokens           int64                `json:"out_tokens"`
	TotalTokens         int64                `json:"total_tokens"`
	AvgTokensPerCall    float64              `json:"avg_tokens_per_call"`
	CacheHitRate        float64              `json:"cache_hit_rate"`
	ObservedMix         telemetryObservedMix `json:"observed_mix"`
	P50MS               float64              `json:"p50_ms"`
	P95MS               float64              `json:"p95_ms"`
	AvgMS               float64              `json:"avg_ms"`
	EffOutTPS           float64              `json:"eff_out_tps"`
	ServedVariants      map[string]int       `json:"served_variants"`
	TopClients          map[string]int       `json:"top_clients"`
	EstimatedUSD        *float64             `json:"estimated_usd"`
	ObservedEffUSDPer1M *float64             `json:"observed_eff_usd_per_1m"`
}

type telemetryAnalysisReport struct {
	UsageFile         string                          `json:"usage_file"`
	Exists            bool                            `json:"exists"`
	Days              int                             `json:"days"`
	WindowStart       string                          `json:"window_start,omitempty"`
	WindowEnd         string                          `json:"window_end,omitempty"`
	TotalCalls        int                             `json:"total_calls"`
	TotalEstimatedUSD float64                         `json:"total_estimated_usd"`
	Clients           map[string]int                  `json:"clients"`
	Models            map[string]telemetryModelReport `json:"models"`
}

type telemetryOptions struct {
	JSONLPath    string
	Days         int
	Provider     string
	HostContains string
	FieldMap     telemetryFieldMap
	Pricing      map[string]parsedPricingEntry
	LocalPricing map[string]config.ModelPricing
	NowUTC       time.Time
}

func (a *app) newUsageTelemetryCmd() *cobra.Command {
	var (
		jsonlPath    string
		days         int
		provider     string
		hostContains string
		fieldMapPath string
		pricingFile  string
		pricingGroup string
		quotaUnitUSD float64
	)
	cmd := &cobra.Command{
		Use:   "telemetry",
		Short: "Analyze external JSONL gateway usage logs for cache hit rate, latency percentiles, and cost",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if strings.TrimSpace(jsonlPath) == "" {
				return errcode.ErrParamMissing.WithMsg("--jsonl is required")
			}
			rt, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer rt.close()

			fm, err := loadTelemetryFieldMap(fieldMapPath)
			if err != nil {
				return err
			}

			var extraPricing map[string]parsedPricingEntry
			if pf := strings.TrimSpace(pricingFile); pf != "" {
				rawPF, readErr := os.ReadFile(pf)
				if readErr != nil {
					return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("failed reading --pricing-file %q: %v", pf, readErr))
				}
				extraPricing, err = parseGenericPricingPayloadDetailed(rawPF, quotaUnitUSD, pricingGroup)
				if err != nil {
					return err
				}
			}

			report, err := analyzeExternalUsageJSONL(telemetryOptions{
				JSONLPath:    strings.TrimSpace(jsonlPath),
				Days:         days,
				Provider:     strings.TrimSpace(provider),
				HostContains: strings.TrimSpace(hostContains),
				FieldMap:     fm,
				Pricing:      extraPricing,
				LocalPricing: rt.cfg.Budget.Pricing,
				NowUTC:       time.Now().UTC(),
			})
			if err != nil {
				return err
			}

			return response.OK(ctx, map[string]any{
				"workspace":           rt.cfg.Workspace.Name,
				"usage_file":          report.UsageFile,
				"exists":              report.Exists,
				"days":                report.Days,
				"window_start":        report.WindowStart,
				"window_end":          report.WindowEnd,
				"total_calls":         report.TotalCalls,
				"total_estimated_usd": report.TotalEstimatedUSD,
				"clients":             report.Clients,
				"models":              report.Models,
			})
		},
	}
	cmd.Flags().StringVar(&jsonlPath, "jsonl", "", "Path to external JSONL usage log file (required)")
	cmd.Flags().IntVar(&days, "days", telemetryDefaultDays, "Lookback window in days (0 = all time)")
	cmd.Flags().StringVar(&provider, "provider", "", "Optional provider filter (matches provider field or <provider>/ request prefix)")
	cmd.Flags().StringVar(&hostContains, "host-contains", "", "Optional substring filter on host field (OR'd with --provider when both set)")
	cmd.Flags().StringVar(&fieldMapPath, "field-map", "", "Optional YAML/JSON file mapping logical fields to custom JSONL keys")
	cmd.Flags().StringVar(&pricingFile, "pricing-file", "", "Optional local pricing JSON file for USD cost estimation")
	cmd.Flags().StringVar(&pricingGroup, "group", "default", "Billing group name for group_ratio lookup in --pricing-file")
	cmd.Flags().Float64Var(&quotaUnitUSD, "quota-unit-usd", telemetryDefaultQuotaUS, "USD per 1M input tokens at model_ratio=1.0")
	return cmd
}

type telemetryModelAcc struct {
	calls          int
	okCalls        int
	statusCounts   map[string]int
	inTokens       int64
	outTokens      int64
	cacheRead      int64
	cacheWrite     int64
	latenciesMS    []float64
	servedVariants map[string]int
	agents         map[string]int
}

func analyzeExternalUsageJSONL(opts telemetryOptions) (telemetryAnalysisReport, error) {
	now := opts.NowUTC
	if now.IsZero() {
		now = time.Now().UTC()
	}
	report := telemetryAnalysisReport{
		UsageFile: opts.JSONLPath,
		Days:      opts.Days,
		Clients:   map[string]int{},
		Models:    map[string]telemetryModelReport{},
	}

	f, err := os.Open(opts.JSONLPath)
	if err != nil {
		if os.IsNotExist(err) {
			report.Exists = false
			return report, nil
		}
		return report, errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("failed opening --jsonl %q: %v", opts.JSONLPath, err))
	}
	defer func() { _ = f.Close() }()
	report.Exists = true

	var cutoff time.Time
	if opts.Days > 0 {
		cutoff = now.Add(-time.Duration(opts.Days) * 24 * time.Hour)
	}

	fm := opts.FieldMap
	if fm.Timestamp == "" {
		fm = defaultTelemetryFieldMap()
	}

	agg := map[string]*telemetryModelAcc{}
	clientCounts := map[string]int{}
	var earliest, latest string
	totalCalls := 0

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), telemetryMaxLineBytes)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		if !telemetryRecordMatchesFilter(rec, fm, opts.Provider, opts.HostContains) {
			continue
		}

		tsStr := telemetryStringField(rec, fm.Timestamp, "timestamp", "ts")
		if !cutoff.IsZero() && tsStr != "" {
			if parsedTS, ok := parseTelemetryTimestamp(tsStr); ok && parsedTS.Before(cutoff) {
				continue
			}
		}
		if tsStr != "" {
			if earliest == "" || tsStr < earliest {
				earliest = tsStr
			}
			if latest == "" || tsStr > latest {
				latest = tsStr
			}
		}

		reqModel := telemetryStringField(rec, fm.RequestModel, "req", "request_model")
		rawModel := telemetryStringField(rec, fm.Model, "model")
		if rawModel == "" {
			rawModel = reqModel
		}
		mid := stripTelemetryModelPrefix(rawModel)
		if mid == "" {
			mid = "unknown"
		}

		agentName := telemetryStringField(rec, fm.Agent, "agent", "client")
		if agentName == "" {
			agentName = "unknown"
		}

		totalCalls++
		clientCounts[agentName]++

		st, ok := agg[mid]
		if !ok {
			st = &telemetryModelAcc{
				statusCounts:   map[string]int{},
				servedVariants: map[string]int{},
				agents:         map[string]int{},
			}
			agg[mid] = st
		}
		st.calls++

		statusInt, hasStatus := telemetryIntField(rec, fm.Status, "status", "status_code")
		if hasStatus {
			st.statusCounts[strconv.FormatInt(statusInt, 10)]++
			if statusInt == telemetrySuccessStatus {
				st.okCalls++
			}
		} else {
			st.statusCounts["unknown"]++
		}

		if v, ok := telemetryIntField(rec, fm.InputTokens, "in", "prompt_tokens", "input_tokens"); ok && v > 0 {
			st.inTokens += v
		}
		if v, ok := telemetryIntField(rec, fm.OutputTokens, "out", "completion_tokens", "output_tokens"); ok && v > 0 {
			st.outTokens += v
		}
		if v, ok := telemetryIntField(rec, fm.CacheReadTokens, "cache_read", "cache_read_tokens"); ok && v > 0 {
			st.cacheRead += v
		}
		if v, ok := telemetryIntField(rec, fm.CacheWriteTokens, "cache_write", "cache_write_tokens"); ok && v > 0 {
			st.cacheWrite += v
		}
		if ms, ok := telemetryFloatField(rec, fm.LatencyMS, "ms", "latency_ms"); ok && ms >= 0 {
			st.latenciesMS = append(st.latenciesMS, ms)
		}
		if served := telemetryStringField(rec, fm.Served, "served"); served != "" {
			st.servedVariants[served]++
		}
		st.agents[agentName]++
	}
	if err := scanner.Err(); err != nil {
		return report, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("failed scanning --jsonl %q: %v", opts.JSONLPath, err))
	}

	totalEstUSD := 0.0
	for mid, st := range agg {
		mRep, estUSD := finalizeTelemetryModelReport(mid, st, opts.Pricing, opts.LocalPricing)
		if estUSD != nil {
			totalEstUSD += *estUSD
		}
		report.Models[mid] = mRep
	}
	report.WindowStart = earliest
	report.WindowEnd = latest
	report.TotalCalls = totalCalls
	report.TotalEstimatedUSD = roundFloat(totalEstUSD, 4)
	report.Clients = topNCounts(clientCounts, telemetryTopClientsMax)
	return report, nil
}

func finalizeTelemetryModelReport(
	modelID string,
	st *telemetryModelAcc,
	extraPricing map[string]parsedPricingEntry,
	localPricing map[string]config.ModelPricing,
) (telemetryModelReport, *float64) {
	totalTok := st.inTokens + st.outTokens + st.cacheRead + st.cacheWrite
	promptTok := st.inTokens + st.cacheRead
	cacheHitRate := 0.0
	if promptTok > 0 {
		cacheHitRate = float64(st.cacheRead) / float64(promptTok)
	}
	successRate := 0.0
	if st.calls > 0 {
		successRate = float64(st.okCalls) / float64(st.calls)
	}

	lats := append([]float64(nil), st.latenciesMS...)
	sort.Float64s(lats)
	p50 := telemetryPercentile(lats, 50)
	p95 := telemetryPercentile(lats, 95)
	sumMS := 0.0
	for _, v := range lats {
		sumMS += v
	}
	avgMS := 0.0
	if len(lats) > 0 {
		avgMS = sumMS / float64(len(lats))
	}
	effOutTPS := 0.0
	if sumMS > 0 {
		effOutTPS = float64(st.outTokens) / (sumMS / telemetryMillisPerSec)
	}

	mix := telemetryObservedMix{}
	if totalTok > 0 {
		denom := float64(totalTok)
		mix = telemetryObservedMix{
			In:         roundFloat(float64(st.inTokens)/denom, 4),
			CacheRead:  roundFloat(float64(st.cacheRead)/denom, 4),
			CacheWrite: roundFloat(float64(st.cacheWrite)/denom, 4),
			Out:        roundFloat(float64(st.outTokens)/denom, 4),
		}
	}

	errCodes := make(map[string]int)
	for k, v := range st.statusCounts {
		if k != "200" {
			errCodes[k] = v
		}
	}

	estUSD := estimateTelemetryModelCost(modelID, st, extraPricing, localPricing)
	var estRounded *float64
	var obsEffPer1M *float64
	if estUSD != nil {
		v := roundFloat(*estUSD, 4)
		estRounded = &v
		if totalTok > 0 {
			eff := roundCost6(*estUSD / (float64(totalTok) / telemetryTokensPer1M))
			obsEffPer1M = &eff
		}
	}

	avgTok := 0.0
	if st.calls > 0 {
		avgTok = roundFloat(float64(totalTok)/float64(st.calls), 1)
	}

	return telemetryModelReport{
		Calls:               st.calls,
		OKCalls:             st.okCalls,
		SuccessRate:         roundFloat(successRate, 4),
		ErrorCodes:          errCodes,
		InTokens:            st.inTokens,
		CacheReadTokens:     st.cacheRead,
		CacheWriteTokens:    st.cacheWrite,
		OutTokens:           st.outTokens,
		TotalTokens:         totalTok,
		AvgTokensPerCall:    avgTok,
		CacheHitRate:        roundFloat(cacheHitRate, 4),
		ObservedMix:         mix,
		P50MS:               roundFloat(p50, 1),
		P95MS:               roundFloat(p95, 1),
		AvgMS:               roundFloat(avgMS, 1),
		EffOutTPS:           roundFloat(effOutTPS, 2),
		ServedVariants:      topNCounts(st.servedVariants, telemetryModelTopMax),
		TopClients:          topNCounts(st.agents, telemetryModelTopMax),
		EstimatedUSD:        estRounded,
		ObservedEffUSDPer1M: obsEffPer1M,
	}, estUSD
}

func estimateTelemetryModelCost(
	modelID string,
	st *telemetryModelAcc,
	extraPricing map[string]parsedPricingEntry,
	localPricing map[string]config.ModelPricing,
) *float64 {
	if entry, ok := lookupParsedPricingEntry(extraPricing, modelID); ok {
		if entry.BillingMode == billingModePerRequest && entry.PerRequestUSD != nil {
			v := (*entry.PerRequestUSD) * float64(st.calls)
			return &v
		}
		v := computeTokenCostUSD(entry.Pricing, st.inTokens, st.outTokens, st.cacheRead, st.cacheWrite)
		return &v
	}
	if p, ok := lookupLocalModelPricing(localPricing, modelID); ok {
		v := computeTokenCostUSD(p, st.inTokens, st.outTokens, st.cacheRead, st.cacheWrite)
		return &v
	}
	return nil
}

func lookupParsedPricingEntry(m map[string]parsedPricingEntry, modelID string) (parsedPricingEntry, bool) {
	if len(m) == 0 {
		return parsedPricingEntry{}, false
	}
	if e, ok := m[modelID]; ok {
		return e, true
	}
	for k, e := range m {
		if strings.EqualFold(k, modelID) {
			return e, true
		}
	}
	return parsedPricingEntry{}, false
}

func lookupLocalModelPricing(m map[string]config.ModelPricing, modelID string) (config.ModelPricing, bool) {
	if len(m) == 0 {
		return config.ModelPricing{}, false
	}
	if p, ok := m[modelID]; ok {
		return p, true
	}
	for k, p := range m {
		if strings.EqualFold(k, modelID) {
			return p, true
		}
	}
	return config.ModelPricing{}, false
}

func computeTokenCostUSD(p config.ModelPricing, inTok, outTok, cacheReadTok, cacheWriteTok int64) float64 {
	cacheReadRate := p.CacheReadPer1M
	if cacheReadRate == 0 && p.InputPer1M > 0 {
		cacheReadRate = p.InputPer1M
	}
	return (float64(inTok)*p.InputPer1M +
		float64(cacheReadTok)*cacheReadRate +
		float64(cacheWriteTok)*p.CacheWritePer1M +
		float64(outTok)*p.OutputPer1M) / telemetryTokensPer1M
}

func telemetryRecordMatchesFilter(rec map[string]any, fm telemetryFieldMap, provider, hostContains string) bool {
	if provider == "" && hostContains == "" {
		return true
	}
	recProvider := telemetryStringField(rec, fm.Provider, "provider")
	recHost := strings.ToLower(telemetryStringField(rec, fm.Host, "host"))
	recReq := telemetryStringField(rec, fm.RequestModel, "req", "request_model")

	if provider != "" {
		if strings.EqualFold(recProvider, provider) || strings.HasPrefix(recReq, provider+"/") {
			return true
		}
	}
	if hostContains != "" && strings.Contains(recHost, strings.ToLower(hostContains)) {
		return true
	}
	return false
}

func telemetryStringField(rec map[string]any, keys ...string) string {
	for _, k := range keys {
		if k == "" {
			continue
		}
		v, ok := rec[k]
		if !ok || v == nil {
			continue
		}
		switch s := v.(type) {
		case string:
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				return trimmed
			}
		case float64:
			return strconv.FormatFloat(s, 'f', -1, 64)
		}
	}
	return ""
}

func telemetryIntField(rec map[string]any, keys ...string) (int64, bool) {
	for _, k := range keys {
		if k == "" {
			continue
		}
		v, ok := rec[k]
		if !ok || v == nil {
			continue
		}
		switch n := v.(type) {
		case float64:
			return int64(n), true
		case int64:
			return n, true
		case int:
			return int64(n), true
		case string:
			if parsed, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64); err == nil {
				return parsed, true
			}
		}
	}
	return 0, false
}

func telemetryFloatField(rec map[string]any, keys ...string) (float64, bool) {
	for _, k := range keys {
		if k == "" {
			continue
		}
		v, ok := rec[k]
		if !ok || v == nil {
			continue
		}
		switch n := v.(type) {
		case float64:
			return n, true
		case int64:
			return float64(n), true
		case int:
			return float64(n), true
		case string:
			if parsed, err := strconv.ParseFloat(strings.TrimSpace(n), 64); err == nil {
				return parsed, true
			}
		}
	}
	return 0, false
}

func parseTelemetryTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func stripTelemetryModelPrefix(raw string) string {
	s := strings.TrimSpace(raw)
	if idx := strings.IndexByte(s, '/'); idx >= 0 && idx < len(s)-1 {
		return strings.TrimSpace(s[idx+1:])
	}
	return s
}

func telemetryPercentile(sortedVals []float64, pct float64) float64 {
	if len(sortedVals) == 0 {
		return 0
	}
	idx := (pct / 100.0) * float64(len(sortedVals)-1)
	lo := int(math.Floor(idx))
	hi := int(math.Ceil(idx))
	if lo == hi {
		return sortedVals[lo]
	}
	return sortedVals[lo]*(float64(hi)-idx) + sortedVals[hi]*(idx-float64(lo))
}

func topNCounts(counts map[string]int, limit int) map[string]int {
	if len(counts) == 0 {
		return map[string]int{}
	}
	type kv struct {
		k string
		v int
	}
	items := make([]kv, 0, len(counts))
	for k, v := range counts {
		items = append(items, kv{k: k, v: v})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].v != items[j].v {
			return items[i].v > items[j].v
		}
		return items[i].k < items[j].k
	})
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	out := make(map[string]int, len(items))
	for _, it := range items {
		out[it.k] = it.v
	}
	return out
}

func roundFloat(val float64, digits int) float64 {
	pow := math.Pow(10, float64(digits))
	return math.Round(val*pow) / pow
}
