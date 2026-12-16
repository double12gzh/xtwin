package doctor

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInspectModelRuntimeWithPolicyViolationsAndCleanPass(t *testing.T) {
	dir := t.TempDir()
	piDir := filepath.Join(dir, "pi")
	ompDir := filepath.Join(dir, "omp")
	if err := os.MkdirAll(piDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(ompDir, 0o700); err != nil {
		t.Fatal(err)
	}

	piModels := filepath.Join(piDir, "models.json")
	piSettings := filepath.Join(piDir, "settings.json")
	piAuth := filepath.Join(piDir, "auth.json")
	ompModels := filepath.Join(ompDir, "models.yml")
	ompConfig := filepath.Join(ompDir, "config.yml")

	t.Setenv(envPiModelsPath, piModels)
	t.Setenv(envPiSettingsPath, piSettings)
	t.Setenv(envPiAuthPath, piAuth)
	t.Setenv(envOMPModelsPath, ompModels)
	t.Setenv(envOMPConfigPath, ompConfig)
	t.Setenv(envModelTelemetryPath, "")

	if err := os.WriteFile(ompModels, []byte(`providers:
  gateway:
    models:
      - id: group/team-alpha
        thinking:
          levels: [low, medium]
  legacy-direct:
    models:
      - id: direct-model
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ompConfig, []byte(`modelRoles:
  coder: gateway/group/team-alpha:high
  reviewer: legacy-direct/direct-model
  triage: gateway/group/missing-model
retry:
  fallbackChains:
    coder:
      - gateway/group/team-alpha:xhigh
      - gateway/group/dead-fallback
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(piModels, []byte(`{
  "providers": {
    "gateway": {
      "models": [
        {"id": "group/team-alpha", "reasoning": false, "contextWindow": 0, "maxTokens": 4096}
      ]
    },
    "legacy-direct": {
      "models": [{"id": "direct-model"}]
    }
  }
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(piSettings, []byte(`{"defaultProvider": "gateway", "defaultModel": "group/team-alpha"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(piAuth, []byte(`{"legacy-direct": {"apiKey": "dummy-test-value"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	policyPath := filepath.Join(dir, "policy.yaml")
	if err := os.WriteFile(policyPath, []byte(`allowed_providers:
  - gateway
forbidden_providers:
  - legacy-direct
require_role_prefix: "gateway/"
require_effort_in_catalog: true
check_pi_default: true
require_pi_default_metadata: true
disallow_stale_pi_auth: true
require_omp_models_file: true
require_pi_models_file: true
`), 0o600); err != nil {
		t.Fatal(err)
	}

	policy, err := LoadModelRuntimePolicy(policyPath)
	if err != nil {
		t.Fatalf("LoadModelRuntimePolicy failed: %v", err)
	}

	rep := InspectModelRuntimeWithPolicy(nil, policy)
	codes := make(map[string]string, len(rep.PolicyFindings))
	for _, f := range rep.PolicyFindings {
		codes[f.Code] = f.Severity
	}

	expectedCodes := []string{
		"OMP_DISALLOWED_PROVIDER",
		"OMP_FORBIDDEN_PROVIDER",
		"OMP_ROLE_UNSUPPORTED_EFFORT",
		"OMP_ROLE_BYPASS_PREFIX",
		"OMP_ROLE_DEAD_MODEL",
		"OMP_FALLBACK_UNSUPPORTED_EFFORT",
		"OMP_FALLBACK_DEAD_MODEL",
		"PI_DISALLOWED_PROVIDER",
		"PI_FORBIDDEN_PROVIDER",
		"PI_DEFAULT_INCOMPLETE_METADATA",
		"PI_STALE_AUTH_KEYS",
	}
	for _, code := range expectedCodes {
		if _, ok := codes[code]; !ok {
			t.Errorf("expected finding %s, got findings: %+v", code, rep.PolicyFindings)
		}
	}

	// Now write a clean compliant config and verify zero findings.
	if err := os.WriteFile(ompModels, []byte(`providers:
  gateway:
    models:
      - id: group/team-alpha
        thinking:
          levels: [low, medium, high]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ompConfig, []byte(`modelRoles:
  coder: gateway/group/team-alpha:medium
retry:
  fallbackChains:
    coder:
      - gateway/group/team-alpha:low
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(piModels, []byte(`{
  "providers": {
    "gateway": {
      "models": [
        {"id": "group/team-alpha", "reasoning": true, "contextWindow": 200000, "maxTokens": 16384}
      ]
    }
  }
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(piAuth, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cleanRep := InspectModelRuntimeWithPolicy(nil, policy)
	if len(cleanRep.PolicyFindings) != 0 {
		t.Fatalf("expected 0 policy findings for compliant runtime, got: %+v", cleanRep.PolicyFindings)
	}
	if cleanRep.OMPModelCount != 1 || cleanRep.PiModelCount != 1 || cleanRep.PiDefaultModel != "gateway/group/team-alpha" {
		t.Fatalf("unexpected clean report metadata: %+v", cleanRep)
	}
}
