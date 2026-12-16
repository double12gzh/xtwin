package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/response"
)

type remotePricingWire struct {
	InputPer1M      *float64 `json:"input_per_1m"`
	OutputPer1M     *float64 `json:"output_per_1m"`
	CacheReadPer1M  *float64 `json:"cache_read_per_1m"`
	CacheWritePer1M *float64 `json:"cache_write_per_1m"`
	Input           *float64 `json:"input"`
	Output          *float64 `json:"output"`
	CacheRead       *float64 `json:"cache_read"`
	CacheReadCamel  *float64 `json:"cacheRead"`
	CacheWrite      *float64 `json:"cache_write"`
	CacheWriteCamel *float64 `json:"cacheWrite"`
}

func (w *remotePricingWire) toModelPricing() (config.ModelPricing, bool) {
	if w == nil {
		return config.ModelPricing{}, false
	}
	inVal, hasIn := firstNonNilFloat(w.InputPer1M, w.Input)
	outVal, hasOut := firstNonNilFloat(w.OutputPer1M, w.Output)
	crVal, hasCR := firstNonNilFloat(w.CacheReadPer1M, w.CacheRead, w.CacheReadCamel)
	cwVal, hasCW := firstNonNilFloat(w.CacheWritePer1M, w.CacheWrite, w.CacheWriteCamel)
	if !hasIn && !hasOut && !hasCR && !hasCW {
		return config.ModelPricing{}, false
	}
	return config.ModelPricing{
		InputPer1M:      inVal,
		OutputPer1M:     outVal,
		CacheReadPer1M:  crVal,
		CacheWritePer1M: cwVal,
	}, true
}

func firstNonNilFloat(vals ...*float64) (float64, bool) {
	for _, v := range vals {
		if v != nil {
			return *v, true
		}
	}
	return 0, false
}

type remoteCatalogModel struct {
	ID             string                         `json:"id"`
	OwnedBy        string                         `json:"owned_by,omitempty"`
	EndpointTypes  []string                       `json:"supported_endpoint_types,omitempty"`
	HasRemotePrice bool                           `json:"has_remote_pricing"`
	RemotePricing  *config.ModelPricing           `json:"remote_pricing,omitempty"`
	BillingMode    string                         `json:"billing_mode,omitempty"`
	PerRequestUSD  *float64                       `json:"per_request_usd,omitempty"`
	TieredRates    map[string]config.ModelPricing `json:"tiered_rates,omitempty"`
	EnableGroups   []string                       `json:"enable_groups,omitempty"`
}

type parsedPricingEntry struct {
	Pricing       config.ModelPricing
	BillingMode   string
	PerRequestUSD *float64
	TieredRates   map[string]config.ModelPricing
	EnableGroups  []string
}

const (
	billingModePerToken   = "per_token"
	billingModeTieredExpr = "tiered_expr"
	billingModePerRequest = "per_request"
)

var (
	tieredExprCallRe = regexp.MustCompile(`tier\(\s*"([^"]+)"\s*,\s*([^)]+)\)`)
	tieredExprTermRe = regexp.MustCompile(`\b(p|c|cr|cc)\s*\*\s*(\d+(?:\.\d+)?)`)
)

var preferredTierOrder = []string{"standard", "le_256k", "peak", "128k", "32k", "base"}

type pricingDiffEntry struct {
	Model         string              `json:"model"`
	Local         config.ModelPricing `json:"local"`
	Remote        config.ModelPricing `json:"remote"`
	ChangedFields []string            `json:"changed_fields"`
}

type catalogReconcileReport struct {
	Workspace         string               `json:"workspace"`
	Offline           bool                 `json:"offline"`
	Endpoint          string               `json:"endpoint,omitempty"`
	RemoteModelCount  int                  `json:"remote_model_count"`
	LocalPricingCount int                  `json:"local_pricing_count"`
	HasDefaultPricing bool                 `json:"has_default_pricing"`
	MatchedCount      int                  `json:"matched_count"`
	InSync            bool                 `json:"in_sync"`
	MissingInLocal    []remoteCatalogModel `json:"missing_in_local"`
	LocalOnly         []string             `json:"local_only"`
	PricingDiffs      []pricingDiffEntry   `json:"pricing_diffs"`
	ActiveModelGaps   []string             `json:"active_model_gaps"`
}

func (a *app) newUsageCatalogCmd() *cobra.Command {
	var (
		baseURL      string
		apiKey       string
		apiKeyEnv    string
		pricingURL   string
		pricingFile  string
		pricingGroup string
		quotaUnitUSD float64
		timeout      time.Duration
		offline      bool
	)
	cmd := &cobra.Command{
		Use:     "catalog",
		Aliases: []string{"reconcile"},
		Short:   "Reconcile online /v1/models or pricing adapter payloads against local budget.pricing",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			rt, err := a.loadRuntime(ctx)
			if err != nil {
				return err
			}
			defer rt.close()

			opts := resolveUsageClientOptions(rt.cfg, baseURL, apiKey, apiKeyEnv, timeout)
			var (
				endpoint     string
				remoteModels []remoteCatalogModel
			)
			if !offline {
				endpoint, err = buildModelsCatalogURL(opts.BaseURL)
				if err != nil {
					return err
				}
				if opts.APIKey == "" && !isLocalEndpointURL(endpoint) {
					return errcode.ErrExecutorFailed.
						WithMsg(fmt.Sprintf("missing API key in env %s for %s", opts.KeyEnv, endpoint)).
						WithHint(fmt.Sprintf("set %s in .env, pass --api-key-env, or run with --offline", opts.KeyEnv))
				}
				remoteModels, err = fetchRemoteModelsCatalog(ctx, endpoint, opts.APIKey, opts.Timeout)
				if err != nil {
					return err
				}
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
			} else if pu := strings.TrimSpace(pricingURL); pu != "" && !offline {
				rawPU, fetchErr := fetchRemotePricingBytes(ctx, pu, opts.APIKey, opts.Timeout)
				if fetchErr != nil {
					return fetchErr
				}
				extraPricing, err = parseGenericPricingPayloadDetailed(rawPU, quotaUnitUSD, pricingGroup)
				if err != nil {
					return err
				}
			}
			if len(extraPricing) > 0 {
				remoteModels = mergePricingEntriesIntoCatalog(remoteModels, extraPricing)
			}

			report := reconcilePricingCatalog(rt.cfg, endpoint, offline && len(extraPricing) == 0, remoteModels)
			return response.OK(ctx, map[string]any{
				"workspace":           report.Workspace,
				"offline":             report.Offline,
				"endpoint":            report.Endpoint,
				"remote_model_count":  report.RemoteModelCount,
				"remote_models":       remoteModels,
				"local_pricing_count": report.LocalPricingCount,
				"has_default_pricing": report.HasDefaultPricing,
				"matched_count":       report.MatchedCount,
				"in_sync":             report.InSync,
				"missing_in_local":    report.MissingInLocal,
				"local_only":          report.LocalOnly,
				"pricing_diffs":       report.PricingDiffs,
				"active_model_gaps":   report.ActiveModelGaps,
			})
		},
	}
	cmd.Flags().StringVar(&baseURL, "base-url", "", "OpenAI-compatible base URL (defaults to executor.base_url or OPENAI_BASE_URL)")
	cmd.Flags().StringVar(&apiKey, "api-key", "", "Explicit API key override (prefer --api-key-env or workspace .env)")
	cmd.Flags().StringVar(&apiKeyEnv, "api-key-env", "", "Env var name holding API key (defaults to executor.api_key_env or OPENAI_API_KEY)")
	cmd.Flags().StringVar(&pricingURL, "pricing-url", "", "Optional upstream pricing JSON URL supporting direct, ratio-based, or tiered expression items")
	cmd.Flags().StringVar(&pricingFile, "pricing-file", "", "Optional local pricing JSON file supporting direct, ratio-based, or tiered expression items")
	cmd.Flags().StringVar(&pricingGroup, "group", "default", "Billing group name for group_ratio lookup in pricing payloads")
	cmd.Flags().Float64Var(&quotaUnitUSD, "quota-unit-usd", 2.0, "USD per 1M input tokens at model_ratio=1.0 for ratio-based pricing items")
	cmd.Flags().DurationVar(&timeout, "timeout", 15*time.Second, "HTTP request timeout for /v1/models")
	cmd.Flags().BoolVar(&offline, "offline", false, "Skip online /v1/models fetch and inspect local budget.pricing (or --pricing-file) only")
	return cmd
}

func fetchRemoteModelsCatalog(ctx context.Context, endpoint, apiKey string, timeout time.Duration) ([]remoteCatalogModel, error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return nil, errcode.ErrExecutorFailed.Wrap(err)
	}
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if reqID := logger.RequestIDFromContext(ctx); reqID != "" {
		req.Header.Set(logger.RequestIDHeader, reqID)
	}

	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("failed fetching %s: %s", endpoint, logger.RedactSecrets(err.Error()))).
			WithHint("verify --base-url / executor.base_url and network connectivity").
			Wrap(err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBodyBytes))
	if err != nil {
		return nil, errcode.ErrExecutorFailed.Wrap(err)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		snippet := logger.RedactSecrets(strings.TrimSpace(string(raw)))
		if len(snippet) > 240 {
			snippet = snippet[:240] + "..."
		}
		return nil, errcode.ErrExecutorFailed.
			WithMsg(fmt.Sprintf("upstream %s returned HTTP %d: %s", endpoint, resp.StatusCode, snippet)).
			WithHint("verify API key and OpenAI-compatible /v1/models endpoint")
	}

	return parseRemoteModelsPayload(raw)
}

func parseRemoteModelsPayload(raw []byte) ([]remoteCatalogModel, error) {
	type wireItem struct {
		ID                     string             `json:"id"`
		OwnedBy                string             `json:"owned_by"`
		SupportedEndpointTypes []string           `json:"supported_endpoint_types"`
		Pricing                *remotePricingWire `json:"pricing"`
		Cost                   *remotePricingWire `json:"cost"`
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errcode.ErrExecutorFailed.WithMsg("empty response from /v1/models")
	}

	var items []wireItem
	if trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, errcode.ErrExecutorFailed.WithMsg("invalid JSON array from /v1/models").Wrap(err)
		}
	} else {
		var wrapper struct {
			Data []wireItem `json:"data"`
		}
		if err := json.Unmarshal(trimmed, &wrapper); err != nil || wrapper.Data == nil {
			return nil, errcode.ErrExecutorFailed.WithMsg("invalid /v1/models payload (expected object with data array)")
		}
		items = wrapper.Data
	}

	seen := make(map[string]struct{}, len(items))
	models := make([]remoteCatalogModel, 0, len(items))
	for _, it := range items {
		id := strings.TrimSpace(it.ID)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}

		var pricing *config.ModelPricing
		if p, ok := it.Pricing.toModelPricing(); ok {
			pricing = &p
		} else if p, ok := it.Cost.toModelPricing(); ok {
			pricing = &p
		}
		models = append(models, remoteCatalogModel{
			ID:             id,
			OwnedBy:        strings.TrimSpace(it.OwnedBy),
			EndpointTypes:  it.SupportedEndpointTypes,
			HasRemotePrice: pricing != nil,
			RemotePricing:  pricing,
		})
	}
	sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })
	return models, nil
}

func reconcilePricingCatalog(cfg *config.Config, endpoint string, offline bool, remoteModels []remoteCatalogModel) catalogReconcileReport {
	wsName := ""
	var pricingMap map[string]config.ModelPricing
	if cfg != nil {
		wsName = cfg.Workspace.Name
		pricingMap = cfg.Budget.Pricing
	}

	localByLower := make(map[string]config.ModelPricing, len(pricingMap))
	localKeys := make([]string, 0, len(pricingMap))
	hasDefault := false
	for k, p := range pricingMap {
		trimmed := strings.TrimSpace(k)
		if trimmed == "" {
			continue
		}
		if strings.EqualFold(trimmed, "default") {
			hasDefault = true
			continue
		}
		localByLower[strings.ToLower(trimmed)] = p
		localKeys = append(localKeys, trimmed)
	}
	sort.Strings(localKeys)

	missingInLocal := make([]remoteCatalogModel, 0)
	pricingDiffs := make([]pricingDiffEntry, 0)
	remoteByLower := make(map[string]remoteCatalogModel, len(remoteModels))
	matchedCount := 0

	for _, rm := range remoteModels {
		keyLower := strings.ToLower(rm.ID)
		remoteByLower[keyLower] = rm
		localP, ok := localByLower[keyLower]
		if !ok {
			missingInLocal = append(missingInLocal, rm)
			continue
		}
		matchedCount++
		if rm.HasRemotePrice && rm.RemotePricing != nil {
			if changed := diffModelPricingFields(localP, *rm.RemotePricing); len(changed) > 0 {
				pricingDiffs = append(pricingDiffs, pricingDiffEntry{
					Model:         rm.ID,
					Local:         localP,
					Remote:        *rm.RemotePricing,
					ChangedFields: changed,
				})
			}
		}
	}

	localOnly := make([]string, 0)
	if !offline {
		for _, lk := range localKeys {
			if _, ok := remoteByLower[strings.ToLower(lk)]; !ok {
				localOnly = append(localOnly, lk)
			}
		}
	}

	activeGaps := collectActiveModelPricingGaps(cfg, localByLower, remoteByLower, offline)
	inSync := !offline && len(missingInLocal) == 0 && len(localOnly) == 0 && len(pricingDiffs) == 0

	return catalogReconcileReport{
		Workspace:         wsName,
		Offline:           offline,
		Endpoint:          endpoint,
		RemoteModelCount:  len(remoteModels),
		LocalPricingCount: len(localKeys),
		HasDefaultPricing: hasDefault,
		MatchedCount:      matchedCount,
		InSync:            inSync,
		MissingInLocal:    missingInLocal,
		LocalOnly:         localOnly,
		PricingDiffs:      pricingDiffs,
		ActiveModelGaps:   activeGaps,
	}
}

func diffModelPricingFields(local, remote config.ModelPricing) []string {
	const eps = 1e-6
	var changed []string
	if math.Abs(local.InputPer1M-remote.InputPer1M) > eps {
		changed = append(changed, "input_per_1m")
	}
	if math.Abs(local.OutputPer1M-remote.OutputPer1M) > eps {
		changed = append(changed, "output_per_1m")
	}
	if math.Abs(local.CacheReadPer1M-remote.CacheReadPer1M) > eps {
		changed = append(changed, "cache_read_per_1m")
	}
	if math.Abs(local.CacheWritePer1M-remote.CacheWritePer1M) > eps {
		changed = append(changed, "cache_write_per_1m")
	}
	return changed
}

func collectActiveModelPricingGaps(
	cfg *config.Config,
	localByLower map[string]config.ModelPricing,
	remoteByLower map[string]remoteCatalogModel,
	offline bool,
) []string {
	if cfg == nil {
		return []string{}
	}
	active := collectConfiguredModels(cfg)
	gaps := make([]string, 0)
	for _, m := range active {
		low := strings.ToLower(m)
		if _, ok := localByLower[low]; !ok {
			gaps = append(gaps, fmt.Sprintf("%s: missing from budget.pricing", m))
		}
		if !offline {
			if _, ok := remoteByLower[low]; !ok {
				gaps = append(gaps, fmt.Sprintf("%s: absent from upstream /v1/models", m))
			}
		}
	}
	return gaps
}

func collectConfiguredModels(cfg *config.Config) []string {
	if cfg == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	add := func(m string) {
		trimmed := strings.TrimSpace(m)
		if trimmed == "" {
			return
		}
		if _, ok := seen[trimmed]; ok {
			return
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	add(cfg.Executor.Model)
	agentNames := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		agentNames = append(agentNames, name)
	}
	sort.Strings(agentNames)
	for _, name := range agentNames {
		add(cfg.Agents[name].Model)
	}
	return out
}

func fetchRemotePricingBytes(ctx context.Context, endpoint, apiKey string, timeout time.Duration) ([]byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, strings.TrimSpace(endpoint), http.NoBody)
	if err != nil {
		return nil, errcode.ErrExecutorFailed.Wrap(err)
	}
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if reqID := logger.RequestIDFromContext(ctx); reqID != "" {
		req.Header.Set(logger.RequestIDHeader, reqID)
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("failed fetching pricing %s: %s", endpoint, logger.RedactSecrets(err.Error()))).Wrap(err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBodyBytes))
	if err != nil {
		return nil, errcode.ErrExecutorFailed.Wrap(err)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		return nil, errcode.ErrExecutorFailed.WithMsg(fmt.Sprintf("upstream pricing %s returned HTTP %d", endpoint, resp.StatusCode))
	}
	return raw, nil
}

// parseTieredExprRates parses tiered expression pricing strings such as
// `tier("standard", p*2 + c*8 + cr*0.2 + cc*2.5)` into primary rates and per-tier rates.
func parseTieredExprRates(expr string, groupRatio float64) (config.ModelPricing, map[string]config.ModelPricing, bool) {
	if strings.TrimSpace(expr) == "" {
		return config.ModelPricing{}, nil, false
	}
	if groupRatio <= 0 {
		groupRatio = 1.0
	}
	matches := tieredExprCallRe.FindAllStringSubmatch(expr, -1)
	if len(matches) == 0 {
		return config.ModelPricing{}, nil, false
	}

	tiers := make(map[string]config.ModelPricing, len(matches))
	order := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) < 3 {
			continue
		}
		tierName := strings.TrimSpace(m[1])
		body := m[2]
		if tierName == "" {
			continue
		}
		termMatches := tieredExprTermRe.FindAllStringSubmatch(body, -1)
		coeffs := make(map[string]float64, len(termMatches))
		for _, tm := range termMatches {
			if len(tm) < 3 {
				continue
			}
			val, err := strconv.ParseFloat(tm[2], 64)
			if err != nil {
				continue
			}
			coeffs[tm[1]] = val * groupRatio
		}
		_, hasP := coeffs["p"]
		_, hasC := coeffs["c"]
		if !hasP && !hasC {
			continue
		}
		inPrice := coeffs["p"]
		outPrice := coeffs["c"]
		cacheRead := inPrice
		if cr, ok := coeffs["cr"]; ok {
			cacheRead = cr
		}
		cacheWrite := coeffs["cc"]
		if _, exists := tiers[tierName]; !exists {
			order = append(order, tierName)
		}
		tiers[tierName] = config.ModelPricing{
			InputPer1M:      roundCost6(inPrice),
			OutputPer1M:     roundCost6(outPrice),
			CacheReadPer1M:  roundCost6(cacheRead),
			CacheWritePer1M: roundCost6(cacheWrite),
		}
	}
	if len(tiers) == 0 {
		return config.ModelPricing{}, nil, false
	}
	for _, preferred := range preferredTierOrder {
		if p, ok := tiers[preferred]; ok {
			return p, tiers, true
		}
	}
	return tiers[order[0]], tiers, true
}

// parseGenericPricingPayloadDetailed parses direct per-1M, ratio-based (with group/cache ratios),
// per-request, and tiered expression pricing payloads with billing metadata.
func parseGenericPricingPayloadDetailed(raw []byte, quotaUnitUSD float64, groupName string) (map[string]parsedPricingEntry, error) {
	type pricingItem struct {
		ID                 string             `json:"id"`
		ModelName          string             `json:"model_name"`
		Model              string             `json:"model"`
		QuotaType          *int               `json:"quota_type"`
		BillingMode        string             `json:"billing_mode"`
		BillingExpr        string             `json:"billing_expr"`
		ModelPrice         *float64           `json:"model_price"`
		ModelRatio         *float64           `json:"model_ratio"`
		CompletionRatio    *float64           `json:"completion_ratio"`
		CacheRatio         *float64           `json:"cache_ratio"`
		CreateCacheRatio   *float64           `json:"create_cache_ratio"`
		CacheCreationRatio *float64           `json:"cache_creation_ratio"`
		EnableGroups       []string           `json:"enable_groups"`
		Pricing            *remotePricingWire `json:"pricing"`
		Cost               *remotePricingWire `json:"cost"`
		InputPer1M         *float64           `json:"input_per_1m"`
		OutputPer1M        *float64           `json:"output_per_1m"`
		CacheReadPer1M     *float64           `json:"cache_read_per_1m"`
		CacheWritePer1M    *float64           `json:"cache_write_per_1m"`
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errcode.ErrParamInvalid.WithMsg("empty pricing payload")
	}

	groupRatio := 1.0
	var items []pricingItem
	if trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, errcode.ErrParamInvalid.WithMsg("invalid pricing JSON array").Wrap(err)
		}
	} else {
		var wrapper struct {
			Data       []pricingItem      `json:"data"`
			GroupRatio map[string]float64 `json:"group_ratio"`
		}
		if err := json.Unmarshal(trimmed, &wrapper); err != nil || wrapper.Data == nil {
			return nil, errcode.ErrParamInvalid.WithMsg("invalid pricing payload (expected JSON array or {data: [...]})")
		}
		items = wrapper.Data
		grp := strings.TrimSpace(groupName)
		if grp == "" {
			grp = "default"
		}
		if r, ok := wrapper.GroupRatio[grp]; ok && r > 0 {
			groupRatio = r
		}
	}

	out := make(map[string]parsedPricingEntry, len(items))
	for _, it := range items {
		name := strings.TrimSpace(it.ID)
		if name == "" {
			name = strings.TrimSpace(it.ModelName)
		}
		if name == "" {
			name = strings.TrimSpace(it.Model)
		}
		if name == "" {
			continue
		}

		if it.Pricing != nil {
			if p, ok := it.Pricing.toModelPricing(); ok {
				out[name] = parsedPricingEntry{Pricing: p, BillingMode: billingModePerToken, EnableGroups: it.EnableGroups}
				continue
			}
		}
		if it.Cost != nil {
			if p, ok := it.Cost.toModelPricing(); ok {
				out[name] = parsedPricingEntry{Pricing: p, BillingMode: billingModePerToken, EnableGroups: it.EnableGroups}
				continue
			}
		}
		if it.InputPer1M != nil || it.OutputPer1M != nil {
			var p config.ModelPricing
			if it.InputPer1M != nil {
				p.InputPer1M = *it.InputPer1M
			}
			if it.OutputPer1M != nil {
				p.OutputPer1M = *it.OutputPer1M
			}
			if it.CacheReadPer1M != nil {
				p.CacheReadPer1M = *it.CacheReadPer1M
			}
			if it.CacheWritePer1M != nil {
				p.CacheWritePer1M = *it.CacheWritePer1M
			}
			out[name] = parsedPricingEntry{Pricing: p, BillingMode: billingModePerToken, EnableGroups: it.EnableGroups}
			continue
		}

		if strings.TrimSpace(it.BillingMode) == billingModeTieredExpr && strings.TrimSpace(it.BillingExpr) != "" {
			if primary, tiers, ok := parseTieredExprRates(it.BillingExpr, groupRatio); ok {
				out[name] = parsedPricingEntry{
					Pricing:      primary,
					BillingMode:  billingModeTieredExpr,
					TieredRates:  tiers,
					EnableGroups: it.EnableGroups,
				}
				continue
			}
		}

		quotaType := 0
		if it.QuotaType != nil {
			quotaType = *it.QuotaType
		}
		if quotaType == 1 {
			perReq := 0.0
			if it.ModelPrice != nil {
				perReq = roundCost6((*it.ModelPrice) * groupRatio)
			}
			out[name] = parsedPricingEntry{
				Pricing:       config.ModelPricing{},
				BillingMode:   billingModePerRequest,
				PerRequestUSD: &perReq,
				EnableGroups:  it.EnableGroups,
			}
			continue
		}

		if quotaType == 0 && it.ModelRatio != nil && *it.ModelRatio > 0 && quotaUnitUSD > 0 {
			inPer1M := roundCost6((*it.ModelRatio) * quotaUnitUSD * groupRatio)
			compRatio := 1.0
			if it.CompletionRatio != nil && *it.CompletionRatio > 0 {
				compRatio = *it.CompletionRatio
			}
			outPer1M := roundCost6(inPer1M * compRatio)
			cacheReadPer1M := 0.0
			if it.CacheRatio != nil {
				cacheReadPer1M = roundCost6(inPer1M * (*it.CacheRatio))
			}
			cacheWritePer1M := 0.0
			if createRatio, ok := firstNonNilFloat(it.CreateCacheRatio, it.CacheCreationRatio); ok {
				cacheWritePer1M = roundCost6(inPer1M * createRatio)
			}
			out[name] = parsedPricingEntry{
				Pricing: config.ModelPricing{
					InputPer1M:      inPer1M,
					OutputPer1M:     outPer1M,
					CacheReadPer1M:  cacheReadPer1M,
					CacheWritePer1M: cacheWritePer1M,
				},
				BillingMode:  billingModePerToken,
				EnableGroups: it.EnableGroups,
			}
		}
	}
	return out, nil
}

func mergePricingEntriesIntoCatalog(base []remoteCatalogModel, extra map[string]parsedPricingEntry) []remoteCatalogModel {
	byLower := make(map[string]int, len(base))
	out := append([]remoteCatalogModel(nil), base...)
	for i, m := range out {
		byLower[strings.ToLower(m.ID)] = i
	}
	extraKeys := make([]string, 0, len(extra))
	for k := range extra {
		extraKeys = append(extraKeys, k)
	}
	sort.Strings(extraKeys)
	for _, k := range extraKeys {
		entry := extra[k]
		pCopy := entry.Pricing
		var perReqCopy *float64
		if entry.PerRequestUSD != nil {
			v := *entry.PerRequestUSD
			perReqCopy = &v
		}
		if idx, ok := byLower[strings.ToLower(k)]; ok {
			out[idx].HasRemotePrice = true
			out[idx].RemotePricing = &pCopy
			out[idx].BillingMode = entry.BillingMode
			out[idx].PerRequestUSD = perReqCopy
			out[idx].TieredRates = entry.TieredRates
			out[idx].EnableGroups = entry.EnableGroups
		} else {
			out = append(out, remoteCatalogModel{
				ID:             k,
				HasRemotePrice: true,
				RemotePricing:  &pCopy,
				BillingMode:    entry.BillingMode,
				PerRequestUSD:  perReqCopy,
				TieredRates:    entry.TieredRates,
				EnableGroups:   entry.EnableGroups,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
