package doctor

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/config"
	"github.com/double12gzh/xtwin/pkg/logger"
	"github.com/double12gzh/xtwin/pkg/sdk"
)

const (
	doctorKindModelRuntime        = "model_runtime"
	doctorCheckModelRuntime       = "model_runtime_fallbacks"
	envPiModelsPath               = "XTWIN_PI_MODELS_PATH"
	envOMPConfigPath              = "XTWIN_OMP_CONFIG_PATH"
	envOMPModelsPath              = "XTWIN_OMP_MODELS_PATH"
	envModelTelemetryPath         = "XTWIN_MODEL_TELEMETRY_PATH"
	modelRuntimeMinTelemetryCalls = 10
	modelRuntimeMaxErrorRatePct   = 15.0
	modelRuntimeHint              = "fix broken or cyclic fallbackChains in ~/.omp/agent/config.yml or ~/.pi/agent/models.json and inspect high-error models"
)

// ModelRuntimeReport describes structured findings from Pi/OMP runtime model configs and telemetry.
type ModelRuntimeReport struct {
	HasCatalog         bool                  `json:"has_catalog"`
	Sources            []string              `json:"sources"`
	KnownModelCount    int                   `json:"known_model_count"`
	KnownModels        []string              `json:"known_models,omitempty"`
	FallbackChainCount int                   `json:"fallback_chain_count"`
	BrokenReferences   []string              `json:"broken_references"`
	Cycles             []string              `json:"cycles"`
	HighErrorModels    []string              `json:"high_error_models"`
	Issues             []string              `json:"issues"`
	PolicyFindings     []ModelRuntimeFinding `json:"policy_findings,omitempty"`
	OMPProviders       []string              `json:"omp_providers,omitempty"`
	PiProviders        []string              `json:"pi_providers,omitempty"`
	OMPModelCount      int                   `json:"omp_model_count,omitempty"`
	OMPRoleCount       int                   `json:"omp_role_count,omitempty"`
	PiModelCount       int                   `json:"pi_model_count,omitempty"`
	PiDefaultModel     string                `json:"pi_default_model,omitempty"`
}

type runtimeModelMeta struct {
	efforts       []string
	hasEfforts    bool
	reasoning     bool
	contextWindow int
	maxTokens     int
}

type runtimeModelCatalogState struct {
	knownModels       map[string]struct{}
	modelRoles        map[string]string
	fallbackChains    map[string][]string
	telemetry         map[string]*modelTelemetryCounters
	sources           []string
	brokenReferences  []string
	cycles            []string
	highErrorModels   []string
	issues            []string
	hasCatalog        bool
	ompModelsExists   bool
	piModelsExists    bool
	ompProviders      []string
	piProviders       []string
	ompModelsByKey    map[string]runtimeModelMeta
	piModelsByKey     map[string]runtimeModelMeta
	piModelsByID      map[string]runtimeModelMeta
	piDefaultProvider string
	piDefaultModel    string
	piSettingsLoaded  bool
	piAuthKeys        []string
	policyFindings    []ModelRuntimeFinding
}

type modelTelemetryCounters struct {
	calls           int
	errors          int
	explicitRatePct float64
	hasExplicitRate bool
}

type piModelsFile struct {
	Providers map[string]struct {
		Models         []json.RawMessage   `json:"models"`
		FallbackChains map[string][]string `json:"fallbackChains"`
	} `json:"providers"`
	FallbackChains map[string][]string `json:"fallbackChains"`
	Retry          struct {
		FallbackChains map[string][]string `json:"fallbackChains"`
	} `json:"retry"`
	Telemetry json.RawMessage `json:"telemetry"`
}

type ompModelsFile struct {
	Providers map[string]struct {
		Models []yaml.Node `yaml:"models"`
	} `yaml:"providers"`
}

type ompConfigFile struct {
	ModelRoles map[string]string `yaml:"modelRoles"`
	Retry      struct {
		FallbackChains map[string][]string `yaml:"fallbackChains"`
	} `yaml:"retry"`
	FallbackChains map[string][]string `yaml:"fallbackChains"`
	Telemetry      any                 `yaml:"telemetry"`
}

// InspectModelRuntime evaluates Pi/OMP runtime model configs and telemetry into a structured JSON report.
func InspectModelRuntime(cfg *config.Config) ModelRuntimeReport {
	return InspectModelRuntimeWithPolicy(cfg, nil)
}

// InspectModelRuntimeWithPolicy evaluates Pi/OMP runtime model configs, telemetry, and optional declarative policy rules.
func InspectModelRuntimeWithPolicy(cfg *config.Config, policy *ModelRuntimePolicy) ModelRuntimeReport {
	piModelsPath, ompConfigPath, ompModelsPath, telemetryPath := resolveRuntimeConfigPaths(cfg)
	piExists := isRegularFile(piModelsPath)
	ompCfgExists := isRegularFile(ompConfigPath)
	ompModelsExists := isRegularFile(ompModelsPath)
	telExists := isRegularFile(telemetryPath)

	if !piExists && !ompCfgExists && !ompModelsExists && !telExists && policy == nil {
		return ModelRuntimeReport{
			Sources:          []string{},
			BrokenReferences: []string{},
			Cycles:           []string{},
			HighErrorModels:  []string{},
			Issues:           []string{},
		}
	}

	state := &runtimeModelCatalogState{
		knownModels:     make(map[string]struct{}),
		modelRoles:      make(map[string]string),
		fallbackChains:  make(map[string][]string),
		telemetry:       make(map[string]*modelTelemetryCounters),
		ompModelsExists: ompModelsExists,
		piModelsExists:  piExists,
		ompModelsByKey:  make(map[string]runtimeModelMeta),
		piModelsByKey:   make(map[string]runtimeModelMeta),
		piModelsByID:    make(map[string]runtimeModelMeta),
	}

	if piExists {
		state.loadPiModelsJSON(piModelsPath)
	}
	if ompModelsExists {
		state.loadOMPModelsYAML(ompModelsPath)
	}
	if ompCfgExists {
		state.loadOMPConfigYAML(ompConfigPath)
	}
	if policy != nil {
		state.loadPiSettingsAndAuth(cfg, piModelsPath)
	}
	state.inspectRuntimeTelemetry(piModelsPath, ompConfigPath, telemetryPath)
	state.validateFallbackChains()
	state.evaluateTelemetryRates()
	if policy != nil {
		state.evaluatePolicy(policy)
	}

	knownList := make([]string, 0, len(state.knownModels))
	for k := range state.knownModels {
		knownList = append(knownList, k)
	}
	sort.Strings(knownList)
	sort.Strings(state.ompProviders)
	sort.Strings(state.piProviders)

	piDef := state.piDefaultModel
	if state.piDefaultProvider != "" && state.piDefaultModel != "" {
		piDef = state.piDefaultProvider + "/" + state.piDefaultModel
	}

	return ModelRuntimeReport{
		HasCatalog:         state.hasCatalog,
		Sources:            nonNilSlice(state.sources),
		KnownModelCount:    len(state.knownModels),
		KnownModels:        knownList,
		FallbackChainCount: len(state.fallbackChains),
		BrokenReferences:   nonNilSlice(state.brokenReferences),
		Cycles:             nonNilSlice(state.cycles),
		HighErrorModels:    nonNilSlice(state.highErrorModels),
		Issues:             nonNilSlice(state.issues),
		PolicyFindings:     state.policyFindings,
		OMPProviders:       state.ompProviders,
		PiProviders:        state.piProviders,
		OMPModelCount:      len(state.ompModelsByKey),
		OMPRoleCount:       len(state.modelRoles),
		PiModelCount:       len(state.piModelsByID),
		PiDefaultModel:     piDef,
	}
}

func nonNilSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func checkModelRuntimeHealth(cfg *config.Config) sdk.HealthReport {
	rep := InspectModelRuntime(cfg)
	if len(rep.Sources) == 0 && !rep.HasCatalog && len(rep.Issues) == 0 {
		return sdk.HealthReport{
			Name:   doctorCheckModelRuntime,
			Kind:   doctorKindModelRuntime,
			State:  sdk.HealthHealthy,
			Detail: "no pi/omp runtime model config found (skipped)",
		}
	}

	if len(rep.Issues) > 0 {
		return sdk.HealthReport{
			Name:       doctorCheckModelRuntime,
			Kind:       doctorKindModelRuntime,
			State:      sdk.HealthWarning,
			Detail:     logger.RedactSecrets(strings.Join(rep.Issues, "; ")),
			ActionHint: modelRuntimeHint,
		}
	}

	return sdk.HealthReport{
		Name:   doctorCheckModelRuntime,
		Kind:   doctorKindModelRuntime,
		State:  sdk.HealthHealthy,
		Detail: fmt.Sprintf("verified %d runtime model(s) and %d fallback chain(s) across %s", rep.KnownModelCount, rep.FallbackChainCount, strings.Join(rep.Sources, ", ")),
	}
}

func resolveRuntimeConfigPaths(cfg *config.Config) (piModelsPath, ompConfigPath, ompModelsPath, telemetryPath string) {
	homeDir, _ := os.UserHomeDir()
	var ok bool

	if piModelsPath, ok = lookupRuntimePathOverride(cfg, envPiModelsPath); !ok && homeDir != "" {
		piModelsPath = filepath.Join(homeDir, ".pi", "agent", "models.json")
	}
	if ompConfigPath, ok = lookupRuntimePathOverride(cfg, envOMPConfigPath); !ok && homeDir != "" {
		ompConfigPath = filepath.Join(homeDir, ".omp", "agent", "config.yml")
	}
	if ompModelsPath, ok = lookupRuntimePathOverride(cfg, envOMPModelsPath); !ok {
		switch {
		case ompConfigPath != "":
			ompModelsPath = filepath.Join(filepath.Dir(ompConfigPath), "models.yml")
		case homeDir != "":
			ompModelsPath = filepath.Join(homeDir, ".omp", "agent", "models.yml")
		}
	}
	telemetryPath, _ = lookupRuntimePathOverride(cfg, envModelTelemetryPath)
	return piModelsPath, ompConfigPath, ompModelsPath, telemetryPath
}

func lookupRuntimePathOverride(cfg *config.Config, key string) (string, bool) {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v, true
	}
	if cfg != nil {
		if cfg.Executors.Pi != nil {
			if v := strings.TrimSpace(cfg.Executors.Pi.Env[key]); v != "" {
				return v, true
			}
		}
		if v := strings.TrimSpace(cfg.Executor.Env[key]); v != "" {
			return v, true
		}
	}
	if _, ok := os.LookupEnv(key); ok {
		return "", true
	}
	return "", false
}

func isRegularFile(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func (s *runtimeModelCatalogState) registerModel(provider, rawID string) {
	base, _ := splitModelAndEffort(strings.TrimSpace(rawID))
	if base == "" {
		return
	}
	s.knownModels[base] = struct{}{}
	prov := strings.TrimSpace(provider)
	if prov == "" {
		return
	}
	prefix := prov + "/"
	if strings.HasPrefix(base, prefix) {
		if trimmed := strings.TrimPrefix(base, prefix); trimmed != "" {
			s.knownModels[trimmed] = struct{}{}
		}
	} else {
		s.knownModels[prefix+base] = struct{}{}
	}
}

func (s *runtimeModelCatalogState) mergeFallbackChains(chains map[string][]string) {
	for k, targets := range chains {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		cleaned := make([]string, 0, len(targets))
		for _, t := range targets {
			if trimmed := strings.TrimSpace(t); trimmed != "" {
				cleaned = append(cleaned, trimmed)
			}
		}
		s.fallbackChains[key] = append(s.fallbackChains[key], cleaned...)
	}
}

func (s *runtimeModelCatalogState) loadPiModelsJSON(path string) {
	s.sources = append(s.sources, "pi:models.json")
	raw, err := os.ReadFile(filepath.Clean(path)) // #nosec G304 -- user-configured or standard ~/.pi/agent/models.json path
	if err != nil {
		s.issues = append(s.issues, fmt.Sprintf("failed reading %s: %v", path, err))
		return
	}
	var parsed piModelsFile
	if err := json.Unmarshal(raw, &parsed); err != nil {
		s.issues = append(s.issues, fmt.Sprintf("invalid JSON in %s: %v", path, err))
		return
	}
	if parsed.Providers != nil {
		s.hasCatalog = true
	}
	for prov, pcfg := range parsed.Providers {
		s.piProviders = appendUniqueString(s.piProviders, prov)
		for _, item := range pcfg.Models {
			var strID string
			if err := json.Unmarshal(item, &strID); err == nil {
				s.registerModel(prov, strID)
				s.recordPiModelMeta(prov, strID, runtimeModelMeta{})
				continue
			}
			var obj struct {
				ID               string   `json:"id"`
				Reasoning        bool     `json:"reasoning"`
				ContextWindow    int      `json:"contextWindow"`
				MaxTokens        int      `json:"maxTokens"`
				ReasoningEfforts []string `json:"reasoningEfforts"`
				SupportedEfforts []string `json:"supportedEfforts"`
				Thinking         *struct {
					Levels []string `json:"levels"`
				} `json:"thinking"`
			}
			if err := json.Unmarshal(item, &obj); err == nil {
				s.registerModel(prov, obj.ID)
				var thinkingLevels []string
				if obj.Thinking != nil {
					thinkingLevels = obj.Thinking.Levels
				}
				effs, hasEffs := extractEffortsSlice(thinkingLevels, obj.ReasoningEfforts, obj.SupportedEfforts)
				s.recordPiModelMeta(prov, obj.ID, runtimeModelMeta{
					efforts:       effs,
					hasEfforts:    hasEffs,
					reasoning:     obj.Reasoning,
					contextWindow: obj.ContextWindow,
					maxTokens:     obj.MaxTokens,
				})
			}
		}
		s.mergeFallbackChains(pcfg.FallbackChains)
	}
	s.mergeFallbackChains(parsed.FallbackChains)
	s.mergeFallbackChains(parsed.Retry.FallbackChains)
	if len(bytes.TrimSpace(parsed.Telemetry)) > 0 {
		s.ingestTelemetryJSON(parsed.Telemetry)
	}
}

func (s *runtimeModelCatalogState) loadOMPModelsYAML(path string) {
	s.sources = append(s.sources, "omp:models.yml")
	raw, err := os.ReadFile(filepath.Clean(path)) // #nosec G304 -- standard ~/.omp/agent/models.yml path
	if err != nil {
		s.issues = append(s.issues, fmt.Sprintf("failed reading %s: %v", path, err))
		return
	}
	var parsed ompModelsFile
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		s.issues = append(s.issues, fmt.Sprintf("invalid YAML in %s: %v", path, err))
		return
	}
	if parsed.Providers != nil {
		s.hasCatalog = true
	}
	for prov, pcfg := range parsed.Providers {
		s.ompProviders = appendUniqueString(s.ompProviders, prov)
		for _, node := range pcfg.Models {
			switch node.Kind {
			case yaml.ScalarNode:
				s.registerModel(prov, node.Value)
				s.recordOMPModelMeta(prov, node.Value, runtimeModelMeta{})
			case yaml.MappingNode:
				var obj struct {
					ID               string   `yaml:"id"`
					ReasoningEfforts []string `yaml:"reasoningEfforts"`
					SupportedEfforts []string `yaml:"supportedEfforts"`
					Thinking         *struct {
						Levels []string `yaml:"levels"`
					} `yaml:"thinking"`
				}
				if decErr := node.Decode(&obj); decErr == nil {
					s.registerModel(prov, obj.ID)
					var thinkingLevels []string
					if obj.Thinking != nil {
						thinkingLevels = obj.Thinking.Levels
					}
					effs, hasEffs := extractEffortsSlice(thinkingLevels, obj.ReasoningEfforts, obj.SupportedEfforts)
					s.recordOMPModelMeta(prov, obj.ID, runtimeModelMeta{
						efforts:    effs,
						hasEfforts: hasEffs,
					})
				}
			}
		}
	}
}

func (s *runtimeModelCatalogState) loadOMPConfigYAML(path string) {
	s.sources = append(s.sources, "omp:config.yml")
	raw, err := os.ReadFile(filepath.Clean(path)) // #nosec G304 -- user-configured or standard ~/.omp/agent/config.yml path
	if err != nil {
		s.issues = append(s.issues, fmt.Sprintf("failed reading %s: %v", path, err))
		return
	}
	var parsed ompConfigFile
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		s.issues = append(s.issues, fmt.Sprintf("invalid YAML in %s: %v", path, err))
		return
	}
	for role, target := range parsed.ModelRoles {
		r := strings.TrimSpace(role)
		t := strings.TrimSpace(target)
		if r != "" && t != "" {
			s.modelRoles[r] = t
		}
	}
	s.mergeFallbackChains(parsed.FallbackChains)
	s.mergeFallbackChains(parsed.Retry.FallbackChains)
	if parsed.Telemetry != nil {
		if rawJSON, mErr := json.Marshal(parsed.Telemetry); mErr == nil {
			s.ingestTelemetryJSON(rawJSON)
		}
	}
}

func (s *runtimeModelCatalogState) validateFallbackChains() {
	if len(s.fallbackChains) == 0 {
		return
	}

	chainKeys := make([]string, 0, len(s.fallbackChains))
	for k := range s.fallbackChains {
		chainKeys = append(chainKeys, k)
	}
	sort.Strings(chainKeys)

	// 1. Validate target references against loaded model catalog when available.
	if s.hasCatalog {
		for _, key := range chainKeys {
			for _, rawTarget := range s.fallbackChains[key] {
				base, _ := splitModelAndEffort(rawTarget)
				if base == "" {
					continue
				}
				if _, ok := s.knownModels[base]; ok {
					continue
				}
				if roleTarget, isRole := s.modelRoles[base]; isRole {
					roleBase, _ := splitModelAndEffort(roleTarget)
					if _, ok := s.knownModels[roleBase]; ok {
						continue
					}
				}
				msg := fmt.Sprintf("broken fallbackChains[%s] target %q not found in runtime model catalog", key, rawTarget)
				s.brokenReferences = append(s.brokenReferences, msg)
				s.issues = append(s.issues, msg)
			}
		}
	}

	// 2. Detect self-loops, role-primary loops, and multi-hop dependency cycles in fallbackChains.
	adj := make(map[string][]string)
	seenSelf := make(map[string]struct{})
	for _, src := range chainKeys {
		srcTrimmed := strings.TrimSpace(src)
		srcBase, srcEffort := splitModelAndEffort(srcTrimmed)
		rolePrimary, isRole := s.modelRoles[srcTrimmed]
		rolePrimaryBase, rolePrimaryEffort := splitModelAndEffort(rolePrimary)

		for _, rawTarget := range s.fallbackChains[src] {
			tgtTrimmed := strings.TrimSpace(rawTarget)
			tgtBase, tgtEffort := splitModelAndEffort(tgtTrimmed)
			if tgtBase == "" {
				continue
			}
			// Self-loop when target matches chain key (identical effort or no effort change).
			if tgtBase == srcBase && tgtEffort == srcEffort {
				sig := srcBase + "->" + tgtBase
				if _, seen := seenSelf[sig]; !seen {
					seenSelf[sig] = struct{}{}
					msg := fmt.Sprintf("cyclic fallbackChains self-reference: %s -> %s", srcTrimmed, tgtTrimmed)
					s.cycles = append(s.cycles, msg)
					s.issues = append(s.issues, msg)
				}
				continue
			}
			// Self-loop when a role's fallback chain points directly back to its own primary model+effort.
			if isRole && rolePrimaryBase != "" && tgtBase == rolePrimaryBase && tgtEffort == rolePrimaryEffort {
				sig := rolePrimaryBase + "->" + tgtBase
				if _, seen := seenSelf[sig]; !seen {
					seenSelf[sig] = struct{}{}
					msg := fmt.Sprintf("cyclic fallbackChains self-reference via role %s: %s -> %s", srcTrimmed, rolePrimary, tgtTrimmed)
					s.cycles = append(s.cycles, msg)
					s.issues = append(s.issues, msg)
				}
				continue
			}
			if srcBase != tgtBase {
				adj[srcBase] = appendUniqueString(adj[srcBase], tgtBase)
			}
		}
	}

	for _, cycle := range detectDirectedCycles(adj) {
		msg := fmt.Sprintf("cyclic fallbackChains dependency: %s", strings.Join(cycle, " -> "))
		s.cycles = append(s.cycles, msg)
		s.issues = append(s.issues, msg)
	}
}

func appendUniqueString(items []string, val string) []string {
	for _, item := range items {
		if item == val {
			return items
		}
	}
	return append(items, val)
}

func detectDirectedCycles(adj map[string][]string) [][]string {
	nodes := make([]string, 0, len(adj))
	for k := range adj {
		nodes = append(nodes, k)
		sort.Strings(adj[k])
	}
	sort.Strings(nodes)

	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	color := make(map[string]int, len(nodes))
	stack := make([]string, 0, len(nodes))
	seenCycles := make(map[string]struct{})
	var cycles [][]string

	var dfs func(u string)
	dfs = func(u string) {
		color[u] = visiting
		stack = append(stack, u)
		for _, v := range adj[u] {
			switch color[v] {
			case visiting:
				idx := -1
				for i, n := range stack {
					if n == v {
						idx = i
						break
					}
				}
				if idx >= 0 {
					cyc := make([]string, 0, len(stack)-idx+1)
					cyc = append(cyc, stack[idx:]...)
					cyc = append(cyc, v)
					sig := canonicalCycleSignature(stack[idx:])
					if _, ok := seenCycles[sig]; !ok {
						seenCycles[sig] = struct{}{}
						cycles = append(cycles, cyc)
					}
				}
			case unvisited:
				dfs(v)
			}
		}
		stack = stack[:len(stack)-1]
		color[u] = visited
	}

	for _, n := range nodes {
		if color[n] == unvisited {
			dfs(n)
		}
	}
	return cycles
}

func canonicalCycleSignature(ring []string) string {
	if len(ring) == 0 {
		return ""
	}
	minIdx := 0
	for i := 1; i < len(ring); i++ {
		if ring[i] < ring[minIdx] {
			minIdx = i
		}
	}
	rotated := make([]string, 0, len(ring))
	rotated = append(rotated, ring[minIdx:]...)
	rotated = append(rotated, ring[:minIdx]...)
	return strings.Join(rotated, "->")
}

func splitModelAndEffort(selector string) (base, effort string) {
	s := strings.TrimSpace(selector)
	idx := strings.LastIndex(s, ":")
	if idx < 0 {
		return s, ""
	}
	tail := strings.ToLower(strings.TrimSpace(s[idx+1:]))
	switch tail {
	case "off", "none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra":
		return strings.TrimSpace(s[:idx]), tail
	default:
		return s, ""
	}
}

func (s *runtimeModelCatalogState) inspectRuntimeTelemetry(piModelsPath, ompConfigPath, explicitTelemetryPath string) {
	candidates := make([]string, 0, 7)
	seen := make(map[string]struct{}, 7)
	addCandidate := func(p string) {
		if strings.TrimSpace(p) == "" {
			return
		}
		clean := filepath.Clean(p)
		if _, ok := seen[clean]; ok {
			return
		}
		seen[clean] = struct{}{}
		candidates = append(candidates, clean)
	}

	addCandidate(explicitTelemetryPath)
	for _, basePath := range []string{piModelsPath, ompConfigPath} {
		if strings.TrimSpace(basePath) == "" {
			continue
		}
		dir := filepath.Dir(basePath)
		addCandidate(filepath.Join(dir, "telemetry.jsonl"))
		addCandidate(filepath.Join(dir, "telemetry.json"))
		addCandidate(filepath.Join(dir, "usage.jsonl"))
	}

	for _, p := range candidates {
		if !isRegularFile(p) {
			continue
		}
		s.sources = appendUniqueString(s.sources, "telemetry:"+filepath.Base(p))
		s.loadTelemetryFile(p)
	}
}

func (s *runtimeModelCatalogState) loadTelemetryFile(path string) {
	raw, err := os.ReadFile(filepath.Clean(path)) // #nosec G304 -- explicit or sibling runtime telemetry path
	if err != nil {
		s.issues = append(s.issues, fmt.Sprintf("failed reading telemetry %s: %v", path, err))
		return
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		if s.ingestTelemetryJSON(trimmed) {
			return
		}
	}
	scanner := bufio.NewScanner(bytes.NewReader(trimmed))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		s.ingestTelemetryRecord([]byte(line))
	}
}

func (s *runtimeModelCatalogState) ingestTelemetryJSON(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	if trimmed[0] == '[' {
		var rows []json.RawMessage
		if err := json.Unmarshal(trimmed, &rows); err != nil {
			return false
		}
		for _, r := range rows {
			s.ingestTelemetryRecord(r)
		}
		return true
	}
	if trimmed[0] != '{' {
		return false
	}

	var obj struct {
		Models     map[string]telemetrySummaryItem `json:"models"`
		ByModel    map[string]telemetrySummaryItem `json:"by_model"`
		Providers  map[string]telemetrySummaryItem `json:"providers"`
		ByProvider map[string]telemetrySummaryItem `json:"by_provider"`
	}
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		matched := false
		for _, m := range []map[string]telemetrySummaryItem{obj.Models, obj.ByModel, obj.Providers, obj.ByProvider} {
			if len(m) == 0 {
				continue
			}
			matched = true
			for k, item := range m {
				s.addTelemetrySummary(k, item)
			}
		}
		if matched {
			return true
		}
	}
	return s.ingestTelemetryRecord(trimmed)
}

type telemetrySummaryItem struct {
	Calls        int     `json:"calls"`
	Errors       int     `json:"errors"`
	ErrorRatePct float64 `json:"error_rate_pct"`
	ErrorRate    float64 `json:"error_rate"`
}

func (s *runtimeModelCatalogState) addTelemetrySummary(key string, item telemetrySummaryItem) {
	name := strings.TrimSpace(key)
	if name == "" {
		return
	}
	c := s.ensureTelemetryCounter(name)
	c.calls += item.Calls
	c.errors += item.Errors
	switch {
	case item.ErrorRatePct > 0:
		c.explicitRatePct = item.ErrorRatePct
		c.hasExplicitRate = true
	case item.ErrorRate > 0:
		rate := item.ErrorRate
		if rate <= 1.0 {
			rate *= 100.0
		}
		c.explicitRatePct = rate
		c.hasExplicitRate = true
	}
}

func (s *runtimeModelCatalogState) ingestTelemetryRecord(raw []byte) bool {
	var rec struct {
		Model    string `json:"model"`
		Req      string `json:"req"`
		Provider string `json:"provider"`
		Status   *int   `json:"status"`
		OK       *bool  `json:"ok"`
		Error    any    `json:"error"`
		Err      string `json:"err"`
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return false
	}
	key := strings.TrimSpace(rec.Model)
	if key == "" {
		key = strings.TrimSpace(rec.Req)
	}
	if key == "" {
		key = strings.TrimSpace(rec.Provider)
	}
	if key == "" {
		return false
	}

	isErr := false
	if rec.Status != nil && *rec.Status >= 400 && *rec.Status != 499 {
		isErr = true
	}
	if rec.OK != nil && !*rec.OK {
		isErr = true
	}
	if strings.TrimSpace(rec.Err) != "" {
		isErr = true
	}
	switch v := rec.Error.(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			isErr = true
		}
	case bool:
		if v {
			isErr = true
		}
	}

	c := s.ensureTelemetryCounter(key)
	c.calls++
	if isErr {
		c.errors++
	}
	return true
}

func (s *runtimeModelCatalogState) ensureTelemetryCounter(key string) *modelTelemetryCounters {
	c, ok := s.telemetry[key]
	if !ok {
		c = &modelTelemetryCounters{}
		s.telemetry[key] = c
	}
	return c
}

func (s *runtimeModelCatalogState) evaluateTelemetryRates() {
	if len(s.telemetry) == 0 {
		return
	}
	keys := make([]string, 0, len(s.telemetry))
	for k := range s.telemetry {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, key := range keys {
		c := s.telemetry[key]
		if c.calls > 0 {
			if c.calls < modelRuntimeMinTelemetryCalls {
				continue
			}
			errPct := (float64(c.errors) / float64(c.calls)) * 100.0
			if errPct >= modelRuntimeMaxErrorRatePct {
				msg := fmt.Sprintf("abnormal error rate for %q: %d/%d (%.1f%% >= %.1f%%)", key, c.errors, c.calls, errPct, modelRuntimeMaxErrorRatePct)
				s.highErrorModels = append(s.highErrorModels, key)
				s.issues = append(s.issues, msg)
			}
			continue
		}
		if c.hasExplicitRate && c.explicitRatePct >= modelRuntimeMaxErrorRatePct {
			msg := fmt.Sprintf("abnormal error rate for %q: %.1f%% >= %.1f%%", key, c.explicitRatePct, modelRuntimeMaxErrorRatePct)
			s.highErrorModels = append(s.highErrorModels, key)
			s.issues = append(s.issues, msg)
		}
	}
}
