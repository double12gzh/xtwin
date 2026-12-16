package doctor

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/double12gzh/xtwin/internal/config"
)

const (
	envPiSettingsPath = "XTWIN_PI_SETTINGS_PATH"
	envPiAuthPath     = "XTWIN_PI_AUTH_PATH"

	findingSeverityP0 = "P0"
	findingSeverityP1 = "P1"
	findingSeverityP2 = "P2"

	findingScopeLocalOMP = "local_omp"
	findingScopeLocalPi  = "local_pi"
)

// ModelRuntimePolicy defines optional declarative compliance rules for Pi/OMP runtime model configs.
type ModelRuntimePolicy struct {
	AllowedProviders         []string `json:"allowed_providers" yaml:"allowed_providers"`
	ForbiddenProviders       []string `json:"forbidden_providers" yaml:"forbidden_providers"`
	RequireRolePrefix        string   `json:"require_role_prefix" yaml:"require_role_prefix"`
	RequireEffortInCatalog   bool     `json:"require_effort_in_catalog" yaml:"require_effort_in_catalog"`
	CheckPiDefault           bool     `json:"check_pi_default" yaml:"check_pi_default"`
	RequirePiDefaultMetadata bool     `json:"require_pi_default_metadata" yaml:"require_pi_default_metadata"`
	DisallowStalePiAuth      bool     `json:"disallow_stale_pi_auth" yaml:"disallow_stale_pi_auth"`
	RequireOMPModelsFile     bool     `json:"require_omp_models_file" yaml:"require_omp_models_file"`
	RequirePiModelsFile      bool     `json:"require_pi_models_file" yaml:"require_pi_models_file"`
}

// ModelRuntimeFinding represents a single structured policy violation discovered during runtime model audit.
type ModelRuntimeFinding struct {
	Severity    string `json:"severity"`
	Code        string `json:"code"`
	Scope       string `json:"scope"`
	Message     string `json:"message"`
	Remediation string `json:"remediation,omitempty"`
	AutoFixable bool   `json:"auto_fixable,omitempty"`
}

// LoadModelRuntimePolicy parses a YAML or JSON ModelRuntimePolicy file.
func LoadModelRuntimePolicy(path string) (*ModelRuntimePolicy, error) {
	cleaned := filepath.Clean(strings.TrimSpace(path))
	raw, err := os.ReadFile(cleaned) // #nosec G304 -- user-supplied policy file path
	if err != nil {
		return nil, fmt.Errorf("failed reading runtime model policy %q: %w", cleaned, err)
	}
	var p ModelRuntimePolicy
	if err := yaml.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("invalid runtime model policy %q: %w", cleaned, err)
	}
	return &p, nil
}

func extractEffortsSlice(thinkingLevels, reasoningEfforts, supportedEfforts []string) ([]string, bool) {
	if len(thinkingLevels) > 0 {
		return normalizeEffortList(thinkingLevels), true
	}
	if len(reasoningEfforts) > 0 {
		return normalizeEffortList(reasoningEfforts), true
	}
	if len(supportedEfforts) > 0 {
		return normalizeEffortList(supportedEfforts), true
	}
	return nil, false
}

func normalizeEffortList(in []string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		if t := strings.ToLower(strings.TrimSpace(v)); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func (s *runtimeModelCatalogState) recordOMPModelMeta(provider, rawID string, meta runtimeModelMeta) {
	base, _ := splitModelAndEffort(strings.TrimSpace(rawID))
	if base == "" {
		return
	}
	prov := strings.TrimSpace(provider)
	if prov != "" {
		key := prov + "/" + strings.TrimPrefix(base, prov+"/")
		s.ompModelsByKey[key] = meta
	} else {
		s.ompModelsByKey[base] = meta
	}
}

func (s *runtimeModelCatalogState) recordPiModelMeta(provider, rawID string, meta runtimeModelMeta) {
	base, _ := splitModelAndEffort(strings.TrimSpace(rawID))
	if base == "" {
		return
	}
	s.piModelsByID[base] = meta
	prov := strings.TrimSpace(provider)
	if prov != "" {
		key := prov + "/" + strings.TrimPrefix(base, prov+"/")
		s.piModelsByKey[key] = meta
	}
}

func (s *runtimeModelCatalogState) loadPiSettingsAndAuth(cfg *config.Config, piModelsPath string) {
	piDir := ""
	if strings.TrimSpace(piModelsPath) != "" {
		piDir = filepath.Dir(piModelsPath)
	} else if homeDir, err := os.UserHomeDir(); err == nil && homeDir != "" {
		piDir = filepath.Join(homeDir, ".pi", "agent")
	}

	settingsPath, ok := lookupRuntimePathOverride(cfg, envPiSettingsPath)
	if !ok && piDir != "" {
		settingsPath = filepath.Join(piDir, "settings.json")
	}
	if isRegularFile(settingsPath) {
		raw, err := os.ReadFile(filepath.Clean(settingsPath)) // #nosec G304 -- standard or env-overridden Pi settings path
		if err == nil {
			var parsed struct {
				DefaultProvider string `json:"defaultProvider"`
				DefaultModel    string `json:"defaultModel"`
			}
			if json.Unmarshal(raw, &parsed) == nil {
				s.piSettingsLoaded = true
				s.piDefaultProvider = strings.TrimSpace(parsed.DefaultProvider)
				s.piDefaultModel = strings.TrimSpace(parsed.DefaultModel)
				s.sources = appendUniqueString(s.sources, "pi:settings.json")
			}
		}
	}

	authPath, ok := lookupRuntimePathOverride(cfg, envPiAuthPath)
	if !ok && piDir != "" {
		authPath = filepath.Join(piDir, "auth.json")
	}
	if isRegularFile(authPath) {
		raw, err := os.ReadFile(filepath.Clean(authPath)) // #nosec G304 -- standard or env-overridden Pi auth path
		if err == nil {
			var parsed map[string]any
			if json.Unmarshal(raw, &parsed) == nil && len(parsed) > 0 {
				keys := make([]string, 0, len(parsed))
				for k := range parsed {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				s.piAuthKeys = keys
				s.sources = appendUniqueString(s.sources, "pi:auth.json")
			}
		}
	}
}

func (s *runtimeModelCatalogState) evaluatePolicy(policy *ModelRuntimePolicy) {
	if policy == nil {
		return
	}
	allowedSet := toLowerSet(policy.AllowedProviders)
	forbiddenSet := toLowerSet(policy.ForbiddenProviders)

	s.evaluateOMPPolicy(policy, allowedSet, forbiddenSet)
	s.evaluatePiPolicy(policy, allowedSet, forbiddenSet)
}

func (s *runtimeModelCatalogState) evaluateOMPPolicy(
	policy *ModelRuntimePolicy,
	allowedSet, forbiddenSet map[string]struct{},
) {
	if policy.RequireOMPModelsFile && !s.ompModelsExists {
		s.addPolicyFinding(ModelRuntimeFinding{
			Severity: findingSeverityP1,
			Code:     "OMP_MODELS_MISSING",
			Scope:    findingScopeLocalOMP,
			Message:  "missing local OMP models.yml catalog",
		})
	}

	if disallowed := filterDisallowedProviders(s.ompProviders, allowedSet); len(disallowed) > 0 {
		s.addPolicyFinding(ModelRuntimeFinding{
			Severity:    findingSeverityP1,
			Code:        "OMP_DISALLOWED_PROVIDER",
			Scope:       findingScopeLocalOMP,
			Message:     fmt.Sprintf("local OMP models.yml contains disallowed provider(s): %s", strings.Join(disallowed, ", ")),
			Remediation: "remove direct providers not permitted by runtime policy",
			AutoFixable: true,
		})
	}
	if forbidden := filterForbiddenProviders(s.ompProviders, forbiddenSet); len(forbidden) > 0 {
		s.addPolicyFinding(ModelRuntimeFinding{
			Severity:    findingSeverityP1,
			Code:        "OMP_FORBIDDEN_PROVIDER",
			Scope:       findingScopeLocalOMP,
			Message:     fmt.Sprintf("local OMP models.yml contains forbidden provider(s): %s", strings.Join(forbidden, ", ")),
			Remediation: "remove forbidden provider entries from OMP models.yml",
			AutoFixable: true,
		})
	}

	roleKeys := make([]string, 0, len(s.modelRoles))
	for r := range s.modelRoles {
		roleKeys = append(roleKeys, r)
	}
	sort.Strings(roleKeys)

	reqPrefix := strings.TrimSpace(policy.RequireRolePrefix)
	for _, role := range roleKeys {
		val := s.modelRoles[role]
		base, effort := splitModelAndEffort(val)
		if reqPrefix != "" && !strings.HasPrefix(base, reqPrefix) {
			s.addPolicyFinding(ModelRuntimeFinding{
				Severity:    findingSeverityP1,
				Code:        "OMP_ROLE_BYPASS_PREFIX",
				Scope:       findingScopeLocalOMP,
				Message:     fmt.Sprintf("OMP role %s=%s does not use required prefix %q", role, val, reqPrefix),
				Remediation: fmt.Sprintf("route role %s through %s*", role, reqPrefix),
			})
			continue
		}
		if len(s.ompModelsByKey) > 0 {
			meta, found := s.ompModelsByKey[base]
			if !found {
				s.addPolicyFinding(ModelRuntimeFinding{
					Severity:    findingSeverityP0,
					Code:        "OMP_ROLE_DEAD_MODEL",
					Scope:       findingScopeLocalOMP,
					Message:     fmt.Sprintf("OMP role %s=%s references unknown model %q", role, val, base),
					Remediation: fmt.Sprintf("replace stale model in OMP config.yml role %s", role),
				})
				continue
			}
			if policy.RequireEffortInCatalog && effort != "" && meta.hasEfforts && !containsString(meta.efforts, effort) {
				s.addPolicyFinding(ModelRuntimeFinding{
					Severity:    findingSeverityP0,
					Code:        "OMP_ROLE_UNSUPPORTED_EFFORT",
					Scope:       findingScopeLocalOMP,
					Message:     fmt.Sprintf("OMP role %s=%s uses unsupported effort :%s (supported: %s)", role, val, effort, strings.Join(meta.efforts, ", ")),
					Remediation: fmt.Sprintf("set role %s effort to one of (%s)", role, strings.Join(meta.efforts, ", ")),
				})
			}
		}
	}

	if len(s.ompModelsByKey) > 0 {
		chainKeys := make([]string, 0, len(s.fallbackChains))
		for k := range s.fallbackChains {
			chainKeys = append(chainKeys, k)
		}
		sort.Strings(chainKeys)
		for _, role := range chainKeys {
			for _, item := range s.fallbackChains[role] {
				base, effort := splitModelAndEffort(item)
				meta, found := s.ompModelsByKey[base]
				if !found {
					if _, isRole := s.modelRoles[base]; isRole {
						continue
					}
					s.addPolicyFinding(ModelRuntimeFinding{
						Severity:    findingSeverityP1,
						Code:        "OMP_FALLBACK_DEAD_MODEL",
						Scope:       findingScopeLocalOMP,
						Message:     fmt.Sprintf("OMP fallbackChains[%s] references unknown model %q", role, item),
						Remediation: fmt.Sprintf("clean up stale target in fallbackChains[%s]", role),
					})
					continue
				}
				if policy.RequireEffortInCatalog && effort != "" && meta.hasEfforts && !containsString(meta.efforts, effort) {
					s.addPolicyFinding(ModelRuntimeFinding{
						Severity:    findingSeverityP1,
						Code:        "OMP_FALLBACK_UNSUPPORTED_EFFORT",
						Scope:       findingScopeLocalOMP,
						Message:     fmt.Sprintf("OMP fallbackChains[%s] target %s uses unsupported effort :%s (supported: %s)", role, item, effort, strings.Join(meta.efforts, ", ")),
						Remediation: fmt.Sprintf("adjust effort in fallbackChains[%s]", role),
					})
				}
			}
		}
	}
}

func (s *runtimeModelCatalogState) evaluatePiPolicy(
	policy *ModelRuntimePolicy,
	allowedSet, forbiddenSet map[string]struct{},
) {
	if policy.RequirePiModelsFile && !s.piModelsExists {
		s.addPolicyFinding(ModelRuntimeFinding{
			Severity: findingSeverityP0,
			Code:     "PI_MODELS_MISSING",
			Scope:    findingScopeLocalPi,
			Message:  "missing local Pi models.json catalog",
		})
	}

	if disallowed := filterDisallowedProviders(s.piProviders, allowedSet); len(disallowed) > 0 {
		s.addPolicyFinding(ModelRuntimeFinding{
			Severity:    findingSeverityP1,
			Code:        "PI_DISALLOWED_PROVIDER",
			Scope:       findingScopeLocalPi,
			Message:     fmt.Sprintf("local Pi models.json contains disallowed provider(s): %s", strings.Join(disallowed, ", ")),
			Remediation: "remove legacy providers from Pi models.json",
		})
	}
	if forbidden := filterForbiddenProviders(s.piProviders, forbiddenSet); len(forbidden) > 0 {
		s.addPolicyFinding(ModelRuntimeFinding{
			Severity:    findingSeverityP1,
			Code:        "PI_FORBIDDEN_PROVIDER",
			Scope:       findingScopeLocalPi,
			Message:     fmt.Sprintf("local Pi models.json contains forbidden provider(s): %s", strings.Join(forbidden, ", ")),
			Remediation: "remove forbidden providers from Pi models.json",
		})
	}

	if policy.CheckPiDefault && s.piSettingsLoaded {
		provOK := true
		if len(allowedSet) > 0 {
			_, provOK = allowedSet[strings.ToLower(s.piDefaultProvider)]
		}
		if _, isForb := forbiddenSet[strings.ToLower(s.piDefaultProvider)]; isForb {
			provOK = false
		}
		meta, inCatalog := s.lookupPiModelMeta(s.piDefaultProvider, s.piDefaultModel)
		if !provOK || s.piDefaultModel == "" || (len(s.piModelsByID) > 0 && !inCatalog) {
			s.addPolicyFinding(ModelRuntimeFinding{
				Severity:    findingSeverityP0,
				Code:        "PI_INVALID_DEFAULT",
				Scope:       findingScopeLocalPi,
				Message:     fmt.Sprintf("local Pi settings.json has invalid default model: %s/%s", s.piDefaultProvider, s.piDefaultModel),
				Remediation: "point Pi defaultProvider/defaultModel to an active allowed catalog entry",
			})
		} else if policy.RequirePiDefaultMetadata && inCatalog {
			if !meta.reasoning || meta.contextWindow <= 0 || meta.maxTokens <= 0 {
				s.addPolicyFinding(ModelRuntimeFinding{
					Severity:    findingSeverityP1,
					Code:        "PI_DEFAULT_INCOMPLETE_METADATA",
					Scope:       findingScopeLocalPi,
					Message:     fmt.Sprintf("local Pi default model %s lacks required metadata (reasoning/contextWindow/maxTokens)", s.piDefaultModel),
					Remediation: "switch Pi default model to an entry with complete metadata",
				})
			}
		}
	}

	if policy.DisallowStalePiAuth && len(s.piAuthKeys) > 0 {
		s.addPolicyFinding(ModelRuntimeFinding{
			Severity:    findingSeverityP2,
			Code:        "PI_STALE_AUTH_KEYS",
			Scope:       findingScopeLocalPi,
			Message:     fmt.Sprintf("local Pi auth.json contains direct credential key(s): %s", strings.Join(s.piAuthKeys, ", ")),
			Remediation: "clear stale direct credentials in Pi auth.json",
			AutoFixable: true,
		})
	}
}

func (s *runtimeModelCatalogState) lookupPiModelMeta(provider, modelID string) (runtimeModelMeta, bool) {
	if provider != "" {
		if m, ok := s.piModelsByKey[provider+"/"+modelID]; ok {
			return m, true
		}
	}
	m, ok := s.piModelsByID[modelID]
	return m, ok
}

func (s *runtimeModelCatalogState) addPolicyFinding(f ModelRuntimeFinding) {
	s.policyFindings = append(s.policyFindings, f)
}

func toLowerSet(items []string) map[string]struct{} {
	if len(items) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(items))
	for _, it := range items {
		if t := strings.ToLower(strings.TrimSpace(it)); t != "" {
			out[t] = struct{}{}
		}
	}
	return out
}

func filterDisallowedProviders(providers []string, allowed map[string]struct{}) []string {
	if len(allowed) == 0 {
		return nil
	}
	var out []string
	for _, p := range providers {
		if _, ok := allowed[strings.ToLower(p)]; !ok {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func filterForbiddenProviders(providers []string, forbidden map[string]struct{}) []string {
	if len(forbidden) == 0 {
		return nil
	}
	var out []string
	for _, p := range providers {
		if _, ok := forbidden[strings.ToLower(p)]; ok {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func containsString(items []string, target string) bool {
	for _, it := range items {
		if strings.EqualFold(it, target) {
			return true
		}
	}
	return false
}
